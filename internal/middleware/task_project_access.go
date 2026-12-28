package middleware

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// taskProjectChildParams are route parameters naming an object that belongs to a
// task, mapped to the query that finds that task's project. They reuse the chat
// scope resolvers so the two guards cannot disagree about where an object lives.
var taskProjectChildParams = map[string]string{
	"dep_id":      chatSessionChildResolvers["dep_id"],
	"comment_id":  chatSessionChildResolvers["comment_id"],
	"artifact_id": chatSessionChildResolvers["artifact_id"],
	"link_id":     chatSessionChildResolvers["link_id"],
	// Decisions answer a question asked on a task; answering or revoking one
	// acts on that task.
	"decision_request_id": `SELECT t.project_id FROM decision_requests d JOIN tasks t ON t.id = d.task_id WHERE d.id = $1 AND t.deleted_at IS NULL`,
	"wait_id":             `SELECT t.project_id FROM task_waits w JOIN tasks t ON t.id = w.task_id WHERE w.id = $1 AND t.deleted_at IS NULL`,
	"decision_id":         `SELECT t.project_id FROM human_gate_decisions d JOIN tasks t ON t.id = d.task_id WHERE d.id = $1 AND t.deleted_at IS NULL`,
	// The same edge named from its blocker (/tasks/:task_id/dependents/…): the
	// project is the blocker's, the task the route acts for.
	"dependent_edge_id": `SELECT t.project_id FROM task_dependencies d JOIN tasks t ON t.id = d.depends_on_task_id WHERE d.id = $1 AND t.deleted_at IS NULL`,
	// A binding proposal is a suggestion about one edge of a task.
	"proposal_id": `SELECT t.project_id FROM dependency_binding_proposals bp JOIN task_dependencies d ON d.id = bp.edge_id JOIN tasks t ON t.id = d.task_id WHERE bp.id = $1 AND t.deleted_at IS NULL`,
	// An acceptance intent is recorded against a task; revoking one acts on it.
	"intent_id": `SELECT t.project_id FROM task_acceptance_intents i JOIN tasks t ON t.id = i.task_id WHERE i.id = $1 AND t.deleted_at IS NULL`,
}

// projectRecordParams are route parameters naming a record that belongs to a
// project rather than to a task: a document and its attachments and comments, a
// custom field, a view, a template, a recurring schedule, a rule, an event. Each
// maps to the query that finds the record's project, which is NULL for a record
// of the workspace itself (a workspace document, a workspace rule) — those stay
// governed by the workspace guard alone.
var projectRecordParams = map[string]string{
	// A deleted document, a deleted recurring schedule, and what hangs on a document, resolves to nothing: the handler
	// answers 404 for it, so a non-member must get that too and not a 403 that
	// tells them the id once existed.
	"doc_id":       `SELECT project_id FROM documents WHERE id = $1 AND deleted_at IS NULL`,
	"att_id":       `SELECT d.project_id FROM document_attachments a JOIN documents d ON d.id = a.document_id WHERE a.id = $1 AND a.deleted_at IS NULL AND d.deleted_at IS NULL`,
	"dcom_id":      `SELECT d.project_id FROM document_comments c JOIN documents d ON d.id = c.document_id WHERE c.id = $1 AND c.deleted_at IS NULL AND d.deleted_at IS NULL`,
	"field_id":     chatSessionChildResolvers["field_id"],
	"view_id":      chatSessionChildResolvers["view_id"],
	"tmpl_id":      chatSessionChildResolvers["tmpl_id"],
	"recurring_id": `SELECT project_id FROM recurring_schedules WHERE id = $1 AND deleted_at IS NULL`,
	// The chat resolver refuses a workspace rule outright; here it must come
	// back as NULL so that it passes, so the filter is dropped.
	"rule_id":  `SELECT project_id FROM rules WHERE id = $1`,
	"event_id": `SELECT project_id FROM event_bus_messages WHERE id = $1`,
}

// EnvProjectRecordAccess selects how RequireTaskProjectMember treats membership
// refusals on projectRecordParams routes. "enforce" answers them and "report"
// (the default) logs project_record_access_would_deny. Agent project viewers
// are denied writes in either mode.
const EnvProjectRecordAccess = "MESH_PROJECT_RECORD_ACCESS"

func projectRecordAccessEnforced() bool {
	return os.Getenv(EnvProjectRecordAccess) == "enforce"
}

// resolveRecordProject runs a projectRecordParams query. found is false when no
// such record exists. A found record with a NULL project returns a nil project.
func resolveRecordProject(c echo.Context, db *sqlx.DB, query, raw string) (*uuid.UUID, bool, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return nil, false, nil
	}
	if db == nil {
		return nil, false, errors.New("project record database unavailable")
	}
	var p uuid.NullUUID
	if err := db.QueryRowContext(c.Request().Context(), query, id).Scan(&p); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !p.Valid {
		return nil, true, nil
	}
	return &p.UUID, true, nil
}

// reportWouldDeny logs a refusal that report mode did not apply.
func reportWouldDeny(c echo.Context, param string, projID *uuid.UUID, reason string) {
	attrs := []any{"param", param, "path", c.Path(), "reason", reason}
	if projID != nil {
		attrs = append(attrs, "project", projID.String())
	}
	if IsAgent(c) {
		if id, err := GetAgentID(c); err == nil {
			attrs = append(attrs, "agent", id.String())
		}
	} else if id, err := GetUserID(c); err == nil {
		attrs = append(attrs, "user", id.String())
	}
	slog.Warn("project_record_access_would_deny", attrs...)
}

// contextKeyProjectAccess carries the request's project access check, set by
// RequireTaskProjectMember for handlers that find tasks or projects in a
// request body, where no route parameter shows them to the guard.
const contextKeyProjectAccess = "project_access"

// ProjectAccessCheck answers, for the request's actor, whether a task's project
// and a project may be reached. An unresolvable task is not reachable.
type ProjectAccessCheck struct {
	Task    func(taskID uuid.UUID) bool
	Project func(projectID uuid.UUID) bool
}

// requestProjectAccess distinguishes reading a reference from writing its project.
type requestProjectAccess struct {
	task    func(uuid.UUID, bool) string
	project func(uuid.UUID, bool) string
}

// SetProjectAccess supplies a membership check for handler tests.
func SetProjectAccess(c echo.Context, check ProjectAccessCheck) {
	denial := func(allowed func(uuid.UUID) bool) func(uuid.UUID, bool) string {
		return func(id uuid.UUID, _ bool) string {
			if allowed != nil && allowed(id) {
				return ""
			}
			return "project access denied"
		}
	}
	c.Set(contextKeyProjectAccess, requestProjectAccess{task: denial(check.Task), project: denial(check.Project)})
}

// MayAccessTask checks visibility, including when a write references another task.
func MayAccessTask(c echo.Context, taskID uuid.UUID) bool {
	check, ok := c.Get(contextKeyProjectAccess).(requestProjectAccess)
	return ok && check.task(taskID, false) == ""
}

// MayAccessProject checks visibility of a project named outside the route.
func MayAccessProject(c echo.Context, projectID uuid.UUID) bool {
	check, ok := c.Get(contextKeyProjectAccess).(requestProjectAccess)
	return ok && check.project(projectID, false) == ""
}

// CheckTaskWrite authorizes a mutation scoped to a task found by the handler.
// inaccessible preserves the caller's response for a missing or invisible task.
func CheckTaskWrite(c echo.Context, taskID uuid.UUID, inaccessible *apierror.Error) *apierror.Error {
	if check, ok := c.Get(contextKeyProjectAccess).(requestProjectAccess); ok {
		return writeAccessError(check.task(taskID, true), inaccessible)
	}
	return inaccessible
}

// CheckProjectWrite is CheckTaskWrite for a project found by the handler.
func CheckProjectWrite(c echo.Context, projectID uuid.UUID, inaccessible *apierror.Error) *apierror.Error {
	if check, ok := c.Get(contextKeyProjectAccess).(requestProjectAccess); ok {
		return writeAccessError(check.project(projectID, true), inaccessible)
	}
	return inaccessible
}

func writeAccessError(denial string, inaccessible *apierror.Error) *apierror.Error {
	switch denial {
	case "":
		return nil
	case projectViewerWriteDenied, projectRoleLookupFailed:
		return apierror.Forbidden(denial)
	default:
		return inaccessible
	}
}

// dbProjectAccess checks projects found by a handler against the admitted
// workspace before applying the project rule, which includes bypasses for some
// actors. The handler may set the workspace after the route middleware starts.
func dbProjectAccess(c echo.Context, db *sqlx.DB, members ProjectRoleMembership) requestProjectAccess {
	denial := func(projID uuid.UUID, write bool) string {
		if db == nil {
			return "project access denied"
		}
		wsID, err := GetWorkspaceID(c)
		if err != nil {
			return "project access denied"
		}
		var projWS uuid.UUID
		if err := db.QueryRowContext(c.Request().Context(),
			`SELECT workspace_id FROM projects WHERE id = $1 AND deleted_at IS NULL`, projID).Scan(&projWS); err != nil || projWS != wsID {
			return "project access denied"
		}
		return projectAccessDenial(c, members, projID, write)
	}
	return requestProjectAccess{
		task: func(taskID uuid.UUID, write bool) string {
			projID, ok := resolveTaskProject(c.Request().Context(), db, taskID.String())
			if !ok {
				return "project access denied"
			}
			return denial(projID, write)
		},
		project: denial,
	}
}

// taskProjectExemptRoutes name a task or document object only to act on the caller's own
// record of it: marking a mention seen changes the caller's inbox, not the
// comment, and a caller who was mentioned outside their projects must still be
// able to clear it.
var taskProjectExemptRoutes = map[string]bool{
	"/api/v1/me/mentions/:comment_id/seen":       true,
	"/api/v1/me/document-mentions/:dcom_id/seen": true,
}

// RequireTaskProjectMember applies project membership to every route that names
// a task — /tasks/:task_id/*, /tasks/by-short-id/:short — or an object of one
// (a comment, an artifact, a dependency edge, a VCS link, a decision), and to
// every route that names a project's record by id (projectRecordParams), the
// latter under EnvProjectRecordAccess.
//
// Those routes carry no :proj_id, so RequireProjectMember cannot sit on them, and
// for a long time they had only the workspace guard: any member of the workspace
// could read and edit the tasks of a project they were not in, by id, while the
// same project's task list under /projects/:proj_id/tasks refused them. The rule
// here is the one RequireProjectMember applies (projectAccessDenial), only the
// project comes from the task.
//
// It also puts the same rule on the request (MayAccessTask, MayAccessProject)
// for handlers that are handed a task or a project in the body.
//
// Registered once on the authenticated API group, after RequireWorkspaceMemberScoped,
// so that a new task route is covered by construction rather than by the author
// remembering a per-route guard. Inert on routes that name no task.
//
// A parameter whose project cannot be found answers 404: the workspace guard has
// already answered 404 for a task that does not exist, so reaching here unresolved
// means it vanished in between, and failing open would be the wrong way to lose
// that race.
func RequireTaskProjectMember(db *sqlx.DB) echo.MiddlewareFunc {
	members := dbProjectMembership{db}
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Set(contextKeyProjectAccess, dbProjectAccess(c, db, members))
			if taskProjectExemptRoutes[c.Path()] {
				return next(c)
			}
			ctx := c.Request().Context()
			write := !isReadMethod(c.Request().Method)
			for _, name := range c.ParamNames() {
				raw := c.Param(name)
				if raw == "" {
					continue
				}
				switch name {
				case "task_id", "short":
					projID, ok := resolveTaskProject(ctx, db, raw)
					if !ok {
						return c.JSON(http.StatusNotFound, apierror.NotFound("Task"))
					}
					if msg := projectAccessDenial(c, members, projID, write); msg != "" {
						return c.JSON(http.StatusForbidden, apierror.Forbidden(msg))
					}
				default:
					if query, isRecord := projectRecordParams[name]; isRecord {
						if refused, err := checkProjectRecord(c, db, members, name, query, raw, write); refused {
							return err
						}
						continue
					}
					query, isChild := taskProjectChildParams[name]
					if !isChild {
						continue
					}
					projID, ok := resolveChildProject(ctx, db, query, raw)
					if !ok {
						return c.JSON(http.StatusNotFound, apierror.NotFound("resource"))
					}
					if msg := projectAccessDenial(c, members, projID, write); msg != "" {
						if name == "decision_request_id" && mayAnswerDecisionRequest(c, db) {
							continue
						}
						return c.JSON(http.StatusForbidden, apierror.Forbidden(msg))
					}
				}
			}
			return next(c)
		}
	}
}

// mayAnswerDecisionRequest grants only the addressed agent's answer command,
// without granting access to the request's project or changing ProjectAccess.
// The command transaction rechecks the addressee and state under a row lock;
// answered requests must reach it too, so that a repeated answer returns 409.
func mayAnswerDecisionRequest(c echo.Context, db *sqlx.DB) bool {
	if db == nil || !IsAgent(c) || c.Request().Method != http.MethodPost ||
		c.Path() != "/api/v1/decision-requests/:decision_request_id/answer" {
		return false
	}
	requestID, err := uuid.Parse(c.Param("decision_request_id"))
	if err != nil {
		return false
	}
	agentID, err := GetAgentID(c)
	if err != nil || agentID == uuid.Nil {
		return false
	}
	workspaceID, err := GetAgentAuthWorkspaceID(c)
	if err != nil || workspaceID == uuid.Nil {
		return false
	}
	var allowed bool
	err = db.GetContext(c.Request().Context(), &allowed, `
		SELECT EXISTS (
			SELECT 1 FROM decision_requests d
			JOIN tasks t ON t.id = d.task_id AND t.deleted_at IS NULL
			JOIN projects p ON p.id = t.project_id
			WHERE d.id = $1 AND d.to_agent_id = $2 AND p.workspace_id = $3
		)`, requestID, agentID, workspaceID)
	return err == nil && allowed
}

// checkProjectRecord applies the project rule to one projectRecordParams value.
// Report mode affects membership refusals. Project viewer writes are always
// refused. Workspace records (NULL project) stay under the workspace guard.
func checkProjectRecord(c echo.Context, db *sqlx.DB, members ProjectRoleMembership, name, query, raw string, write bool) (bool, error) {
	enforce := projectRecordAccessEnforced()
	projID, found, err := resolveRecordProject(c, db, query, raw)
	if err != nil {
		slog.Error("project record lookup failed", "error", err, "path", c.Path())
		if write && IsAgent(c) {
			return true, c.JSON(http.StatusForbidden, apierror.Forbidden(projectRoleLookupFailed))
		}
	}
	if !found {
		// The workspace guard has already answered 404 for a record that does
		// not exist; see RequireTaskProjectMember on why that is not a pass.
		if enforce {
			return true, c.JSON(http.StatusNotFound, apierror.NotFound("resource"))
		}
		return false, nil
	}
	if projID == nil {
		return false, nil
	}
	msg := projectAccessDenial(c, members, *projID, write)
	if msg == "" {
		return false, nil
	}
	if enforce || msg == projectViewerWriteDenied || msg == projectRoleLookupFailed {
		return true, c.JSON(http.StatusForbidden, apierror.Forbidden(msg))
	}
	reportWouldDeny(c, name, projID, msg)
	return false, nil
}
