package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/dashboards"
	"github.com/entire-vc/evc-mesh/internal/extensions/external"
	"github.com/entire-vc/evc-mesh/internal/extensions/uictx"
	"github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// UIContextSigner is what the handler needs of the instance signing service.
type UIContextSigner interface {
	Issue(ctx context.Context, c uictx.Claims) (string, time.Time, error)
	IssueTokenLedgerBenchmark(ctx context.Context, userID, workspaceID uuid.UUID) (string, time.Time, error)
	JWKS(ctx context.Context) ([]byte, error)
}

type extUIMembers interface {
	GetRole(ctx context.Context, workspaceID, userID uuid.UUID) (string, error)
}

type extUIUsers interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error)
}

type extUITasks interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Task, error)
}

type extUIProjects interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Project, error)
}

// extUIBindings reads the binding of an extension to a project (project_integrations).
type extUIBindings interface {
	GetBinding(ctx context.Context, projectID uuid.UUID, extensionID string) (*domain.ProjectIntegration, error)
}

// extUIDashboards finds a saved widget instance on a dashboard the user reads
// (dashboards.Service); a dashboard they may not read, or an instance that is
// not on it, is a *dashboards.Error with status 404 or 403.
type extUIDashboards interface {
	WidgetInstance(ctx context.Context, workspaceID, userID, dashboardID, instanceID uuid.UUID) (*dashboards.WidgetInstance, error)
}

// ExtensionUIHandler serves the Mesh side of iframe screens of external
// extensions: the JWKS and the context token (docs/extensions/ui-iframe.md).
type ExtensionUIHandler struct {
	reg      *extensions.Registry
	signer   UIContextSigner
	members  extUIMembers
	users    extUIUsers
	tasks    extUITasks
	projects extUIProjects
	// projectMembers decides whether the user may be handed a token naming a
	// project — the same rule the API applies to that project's routes.
	projectMembers middleware.ProjectMembership
	// bindings, when set, gate project.view on an enabled binding to the project.
	bindings extUIBindings
	// scope refuses a token for a project the extension's connection is not
	// bound to; nil skips the check (no project-bound connections exist then).
	scope repository.ExtensionProjectScopeRepository
	// selfHosts are lower-cased hostnames the Mesh UI is served from (configured URLs).
	selfHosts []string
	// dashboards checks the dashboard and the instance a dashboard.widget token names;
	// without it no widget token is issued (fail closed).
	dashboards extUIDashboards
}

// WithDashboards lets dashboard.widget tokens be issued: the dashboard must be one
// the user reads, the instance must be on it, of this extension's widget, and a
// project-scoped instance must be set to the project the token names.
func (h *ExtensionUIHandler) WithDashboards(d extUIDashboards) *ExtensionUIHandler {
	h.dashboards = d
	return h
}

func NewExtensionUIHandler(reg *extensions.Registry, signer UIContextSigner, members extUIMembers, users extUIUsers, tasks extUITasks, projects extUIProjects, projectMembers middleware.ProjectMembership) *ExtensionUIHandler {
	return &ExtensionUIHandler{reg: reg, signer: signer, members: members, users: users, tasks: tasks, projects: projects, projectMembers: projectMembers}
}

// WithProjectScope makes ui-context refuse a project or task the extension's
// connection is not bound to (integration_configs.project_scope = 'bound').
func (h *ExtensionUIHandler) WithProjectScope(scope repository.ExtensionProjectScopeRepository) *ExtensionUIHandler {
	h.scope = scope
	return h
}

// WithSelfOrigins registers the configured public URLs of this Mesh instance (MESH_BASE_URL, CORS origins).
func (h *ExtensionUIHandler) WithSelfOrigins(origins ...string) *ExtensionUIHandler {
	for _, o := range origins {
		if host := hostnameOf(o); host != "" {
			h.selfHosts = append(h.selfHosts, host)
		}
	}
	return h
}

// WithProjectBindings makes a project.view context require the extension to be
// enabled in that project, as the project strip shows its tab only then.
func (h *ExtensionUIHandler) WithProjectBindings(b extUIBindings) *ExtensionUIHandler {
	h.bindings = b
	return h
}

// projectAllowed reports whether a screen of extID may be opened in projectID.
// It is the one place a project-level gate for extension screens goes: today the
// project binding, for project.view and for sidebar.item, however its project was named
// (explicitly, or through a task: a token carries the project either way); a per-connection allow-list of
// projects plugs in here too.
func (h *ExtensionUIHandler) projectAllowed(ctx context.Context, slot, extID string, projectID uuid.UUID) bool {
	if h.bindings == nil || (slot != external.SlotProjectView && slot != external.SlotSidebarItem) {
		return true
	}
	b, err := h.bindings.GetBinding(ctx, projectID, extID)
	return err == nil && b != nil && b.Enabled
}

// hostnameOf returns the lower-cased hostname of a URL, an origin or a bare host[:port] ("" if none).
func hostnameOf(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "*" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "//" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

// servedFromMesh reports whether the iframe service host is a host Mesh itself is reached on. The frame
// runs with allow-scripts + allow-same-origin, so on the Mesh origin it could script the parent page and
// remove its own sandbox. Hostnames are compared (any port or scheme), which is stricter than the origin.
func (h *ExtensionUIHandler) servedFromMesh(frameOrigin string, r *http.Request) bool {
	host := hostnameOf(frameOrigin)
	if host == "" {
		return true
	}
	for _, own := range h.selfHosts {
		if own == host {
			return true
		}
	}
	for _, seen := range []string{r.Host, r.Header.Get("X-Forwarded-Host"), r.Header.Get("Origin"), r.Header.Get("Referer")} {
		if hostnameOf(seen) == host {
			return true
		}
	}
	return false
}

// JWKS handles GET /.well-known/jwks.json. Public by design: it carries public keys only.
func (h *ExtensionUIHandler) JWKS(c echo.Context) error {
	doc, err := h.signer.JWKS(c.Request().Context())
	if err != nil {
		if errors.Is(err, uictx.ErrKeyUnavailable) {
			return c.JSON(http.StatusServiceUnavailable, apierror.ServiceUnavailable("signing key is not available on this instance"))
		}
		return handleError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "public, max-age=300")
	return c.Blob(http.StatusOK, "application/jwk-set+json", doc)
}

type uiContextRequest struct {
	WorkspaceID uuid.UUID  `json:"workspace_id"`
	Slot        string     `json:"slot"`
	ProjectID   *uuid.UUID `json:"project_id"`
	TaskID      *uuid.UUID `json:"task_id"`
	// DashboardID and InstanceID identify the widget of a dashboard.widget screen.
	DashboardID *uuid.UUID `json:"dashboard_id"`
	InstanceID  *uuid.UUID `json:"instance_id"`
	// WidgetID is the widget of the manifest's widgets[] (the part after the dot of the instance type).
	WidgetID string `json:"widget_id"`
}

type uiContextResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	// FrameURL is the screen address without the token; the host appends it as ?token=.
	FrameURL string `json:"frame_url"`
	Origin   string `json:"origin"`
	Title    string `json:"title"`
}

// UIContext handles POST /ext/:ext_id/ui-context.
func (h *ExtensionUIHandler) UIContext(c echo.Context) error {
	ctx := c.Request().Context()
	uid, ok := currentUserID(c)
	if !ok {
		return c.JSON(http.StatusForbidden, apierror.Forbidden("a signed-in user is required"))
	}
	var req uiContextRequest
	if err := c.Bind(&req); err != nil || req.WorkspaceID == uuid.Nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("workspace_id and slot are required"))
	}
	if !external.IsFrameSlot(req.Slot) {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("slot must be sidebar.item, task.panel, project.view or dashboard.widget"))
	}
	// A project tab is about its project only: named explicitly, never derived from a task.
	if req.Slot == external.SlotProjectView && (req.ProjectID == nil || req.TaskID != nil) {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("project.view takes project_id and no task_id"))
	}
	// A widget is about its dashboard instance: both ids are required, a task is not part of it,
	// and a project only when the widget is project-scoped.
	if req.Slot == external.SlotDashboardWidget && (req.DashboardID == nil || req.InstanceID == nil || req.WidgetID == "" || req.TaskID != nil) {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("dashboard.widget takes dashboard_id, instance_id and widget_id and no task_id"))
	}
	if req.Slot != external.SlotDashboardWidget && (req.DashboardID != nil || req.InstanceID != nil || req.WidgetID != "") {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("dashboard_id, instance_id and widget_id belong to dashboard.widget only"))
	}
	role, err := h.members.GetRole(ctx, req.WorkspaceID, uid)
	if err != nil || role == "" {
		return c.JSON(http.StatusForbidden, apierror.Forbidden("not a member of this workspace"))
	}
	extID := c.Param("ext_id")
	p, found := h.reg.Get(extID)
	if !found || p.Manifest().Runtime != "external" {
		return c.JSON(http.StatusNotFound, apierror.NotFound("extension"))
	}
	res, err := h.reg.Resolve(ctx, req.WorkspaceID, extID)
	if err != nil {
		return handleError(c, err)
	}
	if !res.Enabled {
		return c.JSON(http.StatusConflict, apierror.Conflict("the extension is not enabled in this workspace"))
	}
	var frame external.Frame
	if req.Slot == external.SlotDashboardWidget {
		// Widgets are offered only while the dashboard.widget slot is consented to (the catalog's rule).
		ok, werr := h.reg.WidgetsAvailable(ctx, req.WorkspaceID, extID)
		if werr != nil {
			return handleError(c, werr)
		}
		if !ok {
			return c.JSON(http.StatusConflict, apierror.Conflict("the extension's dashboard widgets are not available in this workspace"))
		}
		frame, err = external.FrameForWidget(p.Manifest(), res.Settings, req.WidgetID)
		// The token names a project only for a widget declared with scope "project", and such a
		// widget always names one: a workspace widget never gets project context it did not declare.
		if err == nil {
			projectScoped := widgetScope(p.Manifest(), req.WidgetID) == extensions.WidgetScopeProject
			if projectScoped != (req.ProjectID != nil) {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest("project_id is required for a project-scoped widget and not allowed for any other"))
			}
		}
	} else {
		frame, err = external.FrameFor(p.Manifest(), res.Settings, req.Slot)
	}
	if err != nil {
		if errors.Is(err, external.ErrNoScreen) {
			return c.JSON(http.StatusNotFound, apierror.NotFound("screen"))
		}
		return c.JSON(http.StatusConflict, apierror.Conflict(err.Error()))
	}
	if h.servedFromMesh(frame.Origin, c.Request()) {
		return c.JSON(http.StatusConflict, apierror.Conflict("the extension service must not be served from the Mesh host"))
	}
	if req.Slot == external.SlotDashboardWidget {
		if resp := h.checkWidgetInstance(c, uid, req, p.Manifest().ID, extID); resp != nil {
			return resp()
		}
	}

	projectID, taskID := req.ProjectID, req.TaskID
	if taskID != nil {
		t, terr := h.tasks.GetByID(ctx, *taskID)
		if terr != nil || t == nil {
			return c.JSON(http.StatusNotFound, apierror.NotFound("task"))
		}
		pr, perr := h.projects.GetByID(ctx, t.ProjectID)
		if perr != nil || pr == nil || pr.WorkspaceID != req.WorkspaceID {
			// Same answer as a missing task: do not confirm that it exists elsewhere.
			return c.JSON(http.StatusNotFound, apierror.NotFound("task"))
		}
		projectID = &t.ProjectID
	} else if projectID != nil {
		pr, perr := h.projects.GetByID(ctx, *projectID)
		if perr != nil || pr == nil || pr.WorkspaceID != req.WorkspaceID {
			return c.JSON(http.StatusNotFound, apierror.NotFound("project"))
		}
	}
	// The token names the project to the extension service, which acts on it with
	// the user's identity; it must not name one the user could not open here.
	// Answered like a missing object so the refusal does not confirm it exists.
	if projectID != nil && !middleware.UserMayAccessProject(ctx, h.projectMembers, *projectID, uid, role) {
		if taskID != nil {
			return c.JSON(http.StatusNotFound, apierror.NotFound("task"))
		}
		return c.JSON(http.StatusNotFound, apierror.NotFound("project"))
	}
	if projectID != nil && !h.projectAllowed(ctx, req.Slot, extID, *projectID) {
		return c.JSON(http.StatusConflict, apierror.Conflict("the extension is not enabled in this project"))
	}

	if projectID != nil && h.scope != nil {
		allowed, serr := h.scope.AllowsProjectFor(ctx, req.WorkspaceID, h.reg.Canonical(extID), *projectID)
		if serr != nil {
			return handleError(c, serr)
		}
		if !allowed {
			return c.JSON(http.StatusForbidden, apierror.Forbidden("this project is not available to the extension"))
		}
	}

	user, err := h.users.GetByID(ctx, uid)
	if err != nil || user == nil {
		return c.JSON(http.StatusForbidden, apierror.Forbidden("a signed-in user is required"))
	}
	token, exp, err := h.signer.Issue(ctx, uictx.Claims{
		UserID: uid, Email: user.Email, WorkspaceID: req.WorkspaceID,
		ProjectID: projectID, TaskID: taskID, DashboardID: req.DashboardID, InstanceID: req.InstanceID, Roles: []string{role}, Audience: extID,
	})
	if err != nil {
		if errors.Is(err, uictx.ErrKeyUnavailable) {
			return c.JSON(http.StatusServiceUnavailable, apierror.ServiceUnavailable("signing key is not available on this instance"))
		}
		return handleError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, uiContextResponse{Token: token, ExpiresAt: exp, FrameURL: frame.URL, Origin: frame.Origin, Title: frame.Title})
}

// checkWidgetInstance verifies what a dashboard.widget token will name: the dashboard is one
// the user reads in this workspace, the instance is on it, it is an instance of this
// extension's widget, and a project-scoped instance is set to the requested project. The
// token is signed only after this; every refusal is the same 404, so it confirms nothing
// about dashboards or instances the user cannot see. A nil result means the check passed.
func (h *ExtensionUIHandler) checkWidgetInstance(c echo.Context, uid uuid.UUID, req uiContextRequest, manifestID, extID string) func() error {
	gone := func() error { return c.JSON(http.StatusNotFound, apierror.NotFound("widget instance")) }
	if h.dashboards == nil {
		return func() error {
			return c.JSON(http.StatusServiceUnavailable, apierror.ServiceUnavailable("dashboards are not available on this instance"))
		}
	}
	inst, err := h.dashboards.WidgetInstance(c.Request().Context(), req.WorkspaceID, uid, *req.DashboardID, *req.InstanceID)
	if err != nil {
		var de *dashboards.Error
		if errors.As(err, &de) && (de.Status == http.StatusNotFound || de.Status == http.StatusForbidden) {
			return gone
		}
		return func() error { return handleError(c, err) }
	}
	if inst.Type != extensions.WidgetType(manifestID, req.WidgetID) && inst.Type != extensions.WidgetType(extID, req.WidgetID) {
		return gone
	}
	if req.ProjectID != nil {
		var settings struct {
			ProjectID string `json:"project_id"`
		}
		if len(inst.Settings) == 0 || json.Unmarshal(inst.Settings, &settings) != nil {
			return gone
		}
		if pid, perr := uuid.Parse(settings.ProjectID); perr != nil || pid != *req.ProjectID {
			return gone
		}
	}
	return nil
}

// widgetScope is the declared scope of widget id in manifest m ("" when absent).
func widgetScope(m extensions.Manifest, id string) string {
	for _, w := range m.Widgets {
		if w.ID == id {
			return w.Scope
		}
	}
	return ""
}
