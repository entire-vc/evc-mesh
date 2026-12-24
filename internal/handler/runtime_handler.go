package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type RuntimeHandler struct{ repo repository.RuntimeRepository }

func NewRuntimeHandler(repo repository.RuntimeRepository) *RuntimeHandler {
	return &RuntimeHandler{repo: repo}
}

func runtimeActor(c echo.Context) repository.RuntimeActor {
	user, _ := mw.GetUserID(c)
	agent, _ := mw.GetAgentID(c)
	authWS, _ := mw.GetAgentAuthWorkspaceID(c)
	_, connector := mw.GetOAuthConnectorUserID(c)
	return repository.RuntimeActor{UserID: user, AgentID: agent, AuthWorkspaceID: authWS, AuthGrantID: mw.AgentKeyGrantID(c), Connector: connector}
}

func runtimeWorkspace(c echo.Context) (uuid.UUID, error) {
	ws, err := uuid.Parse(c.Param("ws_id"))
	if err != nil || ws == uuid.Nil {
		return uuid.Nil, apierror.BadRequest("invalid workspace_id")
	}
	return ws, nil
}

func runtimeOwner(c echo.Context) (uuid.UUID, error) {
	owner, err := uuid.Parse(c.QueryParam("resource_owner_workspace_id"))
	if err != nil || owner == uuid.Nil {
		return uuid.Nil, apierror.BadRequest("resource_owner_workspace_id is required")
	}
	return owner, nil
}

func runtimeBody(c echo.Context, target any, required ...string) error {
	return runtimeBodyWith(c, domain.DecodeRuntimeJSON, target, required...)
}

func runtimeBodyWith(c echo.Context, decode func([]byte, any) error, target any, required ...string) error {
	data, err := io.ReadAll(http.MaxBytesReader(c.Response(), c.Request().Body, 1<<20))
	if err != nil || decode(data, target) != nil {
		return apierror.BadRequest("invalid runtime request")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return apierror.BadRequest("invalid runtime request")
	}
	for _, key := range required {
		if _, ok := fields[key]; !ok {
			return apierror.BadRequest("missing required runtime field")
		}
	}
	return nil
}

func (h *RuntimeHandler) Inventory(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.Inventory(c.Request().Context(), ws, runtimeActor(c))
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

func (h *RuntimeHandler) Save(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	var input repository.RuntimeSave
	// enabled is still accepted but ignored: the Runner is switched only by
	// POST /extensions/runner/enable|disable.
	if err = runtimeBody(c, &input, "if_revision", "config"); err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.Save(c.Request().Context(), ws, runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

// Restore saves a stored revision's catalog as the next revision (history tab).
func (h *RuntimeHandler) Restore(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	var input repository.RuntimeRestore
	if err = runtimeBody(c, &input, "if_revision", "revision"); err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.Restore(c.Request().Context(), ws, runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

// Revisions lists catalog revisions newest first: number, author, time (limit 1..200, default 50).
func (h *RuntimeHandler) Revisions(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	limit := 50
	if raw := c.QueryParam("limit"); raw != "" {
		if limit, err = strconv.Atoi(raw); err != nil || limit < 1 || limit > 200 {
			return handleError(c, apierror.BadRequest("invalid limit"))
		}
	}
	value, err := h.repo.Revisions(c.Request().Context(), ws, runtimeActor(c), limit)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

func (h *RuntimeHandler) Report(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	var input domain.RuntimeReport
	if err = runtimeBody(c, &input, "schema_version", "revision", "digest", "status", "capabilities", "emergency_paused", "pools"); err != nil {
		return handleError(c, err)
	}
	if err = h.repo.Report(c.Request().Context(), ws, c.Param("controller_ref"), runtimeActor(c), input); err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]bool{"recorded": true, "launch_authorized": false})
}

// ReportQuota accepts detailed quota observations. Additive to Report; like it,
// the answer never authorizes a launch.
func (h *RuntimeHandler) ReportQuota(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	var input domain.RuntimeQuotaReport
	if err = runtimeBody(c, &input, "schema_version", "observations"); err != nil {
		return handleError(c, err)
	}
	if err = h.repo.ReportQuota(c.Request().Context(), ws, c.Param("controller_ref"), runtimeActor(c), input); err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{"recorded": len(input.Observations), "launch_authorized": false})
}

func (h *RuntimeHandler) QuotaObservations(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.QuotaObservations(c.Request().Context(), ws, c.Param("controller_ref"), runtimeActor(c))
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

// Desired lets a controller read its own slice of the desired catalog with the
// reporter key it already reports with. The digest is the ETag: a controller
// that is up to date gets 304 without the body.
func (h *RuntimeHandler) Desired(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.Desired(c.Request().Context(), ws, c.Param("controller_ref"), runtimeActor(c))
	if err != nil {
		return handleError(c, err)
	}
	// The tag covers the whole body (revision, enabled and the controller's
	// slice), not just the catalog digest: a save that only flips enabled
	// keeps the digest but must not answer 304.
	body, err := json.Marshal(value)
	if err != nil {
		return handleError(c, err)
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	c.Response().Header().Set("ETag", etag)
	c.Response().Header().Set("Cache-Control", "private, no-cache")
	for _, candidate := range strings.Split(c.Request().Header.Get("If-None-Match"), ",") {
		candidate = strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
		if candidate == etag || candidate == "*" {
			return c.NoContent(http.StatusNotModified)
		}
	}
	return c.JSONBlob(http.StatusOK, body)
}

func (h *RuntimeHandler) Binding(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	owner, err := runtimeOwner(c)
	if err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.Binding(c.Request().Context(), owner, ws, c.Param("binding_id"), runtimeActor(c))
	if err != nil {
		return handleError(c, err)
	}
	if owner != ws {
		value = narrowBindingForReceiver(value)
	}
	return c.JSON(http.StatusOK, value)
}

// narrowBindingForReceiver limits the raw binding of a view read by a workspace
// other than the resource owner to what its admission permits: the owner's full
// profile list and the policy entries of other profiles stay with the owner.
func narrowBindingForReceiver(v *repository.RuntimeBindingView) *repository.RuntimeBindingView {
	out := *v
	admitted := func(ref string) bool { return slices.Contains(v.Admission.PermittedProfiles, ref) }
	keep := func(refs []string) []string {
		kept := []string{}
		for _, ref := range refs {
			if admitted(ref) {
				kept = append(kept, ref)
			}
		}
		return kept
	}
	b := v.Binding
	b.PermittedProfiles = keep(b.PermittedProfiles)
	b.KeepReservationLimits(b.PermittedProfiles)
	b.Policy.PrimaryProfiles = keep(b.Policy.PrimaryProfiles)
	b.Policy.QuotaEdges = map[string][]string{}
	for from, targets := range v.Binding.Policy.QuotaEdges {
		if admitted(from) {
			b.Policy.QuotaEdges[from] = keep(targets)
		}
	}
	b.Policy.PreferredAccounts = map[string]string{}
	for provider, account := range v.Binding.Policy.PreferredAccounts {
		for _, ref := range b.PermittedProfiles {
			if v.Profiles[ref].AccountRef == account {
				b.Policy.PreferredAccounts[provider] = account
				break
			}
		}
	}
	out.Binding = b
	return &out
}

func (h *RuntimeHandler) Admit(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	owner, err := runtimeOwner(c)
	if err != nil {
		return handleError(c, err)
	}
	var input repository.RuntimeAdmissionInput
	if err = runtimeBody(c, &input, "if_revision", "enabled", "permitted_profiles"); err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.Admit(c.Request().Context(), owner, ws, c.Param("binding_id"), runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

func (h *RuntimeHandler) TaskAdmission(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	owner, err := runtimeOwner(c)
	if err != nil {
		return handleError(c, err)
	}
	task, err := uuid.Parse(c.QueryParam("task_id"))
	if err != nil || task == uuid.Nil {
		return handleError(c, apierror.BadRequest("invalid task_id"))
	}
	actor := runtimeActor(c)
	if actor.AgentID != uuid.Nil && !mw.MayAccessTask(c, task) {
		return handleError(c, apierror.NotFound("Task"))
	}
	value, err := h.repo.TaskAdmission(c.Request().Context(), owner, ws, c.Param("binding_id"), actor, c.QueryParam("profile_id"), task)
	if err != nil {
		return handleError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "private, no-store")
	return c.JSON(http.StatusOK, value)
}

func (h *RuntimeHandler) SetTaskAdmission(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	owner, err := runtimeOwner(c)
	if err != nil {
		return handleError(c, err)
	}
	var input repository.RuntimeTaskAdmissionInput
	err = runtimeBody(c, &input, "if_revision", "if_catalog_revision", "agent_id", "task_id", "profile_id", "model", "enabled")
	if err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.SetTaskAdmission(c.Request().Context(), owner, ws, c.Param("binding_id"), runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

// SetPolicy changes the routing policy of one binding without the client
// resending (or being able to read back) the catalog's credential references.
func (h *RuntimeHandler) SetPolicy(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	owner, err := runtimeOwner(c)
	if err != nil {
		return handleError(c, err)
	}
	var input repository.RuntimePolicySave
	if err = runtimeBody(c, &input, "if_revision", "policy"); err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.SetBindingPolicy(c.Request().Context(), owner, ws, c.Param("binding_id"), runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

func (h *RuntimeHandler) SetReservationLimit(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	owner, err := runtimeOwner(c)
	if err != nil {
		return handleError(c, err)
	}
	var input repository.RuntimeReservationLimitSave
	if err = runtimeBody(c, &input, "if_revision", "profile_ref", "max_concurrency"); err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.SetBindingReservationLimit(c.Request().Context(), owner, ws, c.Param("binding_id"), runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

// Preview explains which profile the resolver would pick. It is advisory:
// the response always carries launch_authorized=false.
func (h *RuntimeHandler) Preview(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	owner, err := runtimeOwner(c)
	if err != nil {
		return handleError(c, err)
	}
	var input domain.RuntimePreviewInput
	if err = runtimeBody(c, &input, "purpose", "required_capabilities"); err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.Preview(c.Request().Context(), owner, ws, c.Param("binding_id"), runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	value.LaunchAuthorized = false
	return c.JSON(http.StatusOK, value)
}

// Provenance records controller-attested authorship of one exact artifact
// revision. Only the controller's exact owner-workspace key may call it.
func (h *RuntimeHandler) Provenance(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	artifact, err := uuid.Parse(c.Param("provenance_artifact_id"))
	if err != nil || artifact == uuid.Nil {
		return handleError(c, apierror.BadRequest("invalid artifact_id"))
	}
	var input domain.RuntimeProvenanceReport
	if err = runtimeBody(c, &input, "controller_ref", "artifact_revision", "complete", "authors"); err != nil {
		return handleError(c, err)
	}
	input.ArtifactID = artifact
	if err = h.repo.Attest(c.Request().Context(), ws, input.ControllerRef, runtimeActor(c), input); err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]bool{"recorded": true, "launch_authorized": false})
}

// runtimeReservationScope parses the path and query shared by every
// reservation route: receiving workspace, explicit owner and binding ref.
func runtimeReservationScope(c echo.Context, withID bool) (ws, owner, id uuid.UUID, err error) {
	if ws, err = runtimeWorkspace(c); err != nil {
		return
	}
	if owner, err = runtimeOwner(c); err != nil {
		return
	}
	if withID {
		id, err = uuid.Parse(c.Param("reservation_id"))
		if err != nil || id == uuid.Nil {
			err = apierror.BadRequest("invalid reservation_id")
		}
	}
	return
}

// AssignOpsPrechange records the source owner's independent reviewer assignment.
func (h *RuntimeHandler) AssignOpsPrechange(c echo.Context) error {
	ws, owner, _, err := runtimeReservationScope(c, false)
	if err != nil {
		return handleError(c, err)
	}
	var input domain.RuntimeOpsPrechangeInput
	if err = runtimeBody(c, &input, "task_id", "reviewer_id", "profile_id", "request_id"); err != nil {
		return handleError(c, err)
	}
	if !mw.MayAccessTask(c, input.TaskID) {
		return handleError(c, apierror.NotFound("Task"))
	}
	value, err := h.repo.AssignOpsPrechange(c.Request().Context(), owner, ws, c.Param("binding_id"), runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

func (h *RuntimeHandler) CheckW3Capacity(c echo.Context) error {
	ws, owner, _, err := runtimeReservationScope(c, false)
	if err != nil {
		return handleError(c, err)
	}
	var input domain.RuntimeW3CapacityInput
	if err = runtimeBody(c, &input, "profile_id", "task_id", "checkout_generation", "checkout_request_id",
		"w3_writer_reservation_id", "worker_ref", "expected_catalog_revision", "expected_catalog_digest",
		"expected_admission_revision", "expected_profile_revision", "expected_pool_set_digest"); err != nil {
		return handleError(c, err)
	}
	if !mw.MayAccessTask(c, input.TaskID) {
		return handleError(c, apierror.NotFound("Task"))
	}
	result, err := h.repo.CheckW3Capacity(c.Request().Context(), owner, ws, c.Param("binding_id"), runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
	return c.JSON(http.StatusOK, result)
}

// AcquireReservation atomically reserves identity cap, task writer, worker and
// every server-derived pool. 201 on creation, 200 on an idempotent replay.
func (h *RuntimeHandler) AcquireReservation(c echo.Context) error {
	ws, owner, _, err := runtimeReservationScope(c, false)
	if err != nil {
		return handleError(c, err)
	}
	var input domain.RuntimeAcquireInput
	if err = runtimeBody(c, &input, "idempotency_key", "profile_id", "task_id", "checkout_generation", "checkout_request_id", "worker_ref",
		"expected_catalog_revision", "expected_catalog_digest", "expected_admission_revision", "expected_profile_revision",
		"expected_pool_set_digest", "ttl_seconds"); err != nil {
		return handleError(c, err)
	}
	// The route guard checked the workspace in the path, not the task named in
	// the body; the repository only pins the task to that workspace.
	if !mw.MayAccessTask(c, input.TaskID) {
		return handleError(c, apierror.NotFound("Task"))
	}
	value, created, err := h.repo.AcquireReservation(c.Request().Context(), owner, ws, c.Param("binding_id"), runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	if created {
		return c.JSON(http.StatusCreated, value)
	}
	return c.JSON(http.StatusOK, value)
}

func (h *RuntimeHandler) ConsumeReservation(c echo.Context) error {
	ws, owner, id, err := runtimeReservationScope(c, true)
	if err != nil {
		return handleError(c, err)
	}
	var input domain.RuntimeConsumeInput
	if err = runtimeBody(c, &input, "fence", "checkout_generation", "run_lease_seconds"); err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.ConsumeReservation(c.Request().Context(), owner, ws, c.Param("binding_id"), id, runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

// RenewReservation is the run-lease heartbeat of the exact original writer.
func (h *RuntimeHandler) RenewReservation(c echo.Context) error {
	ws, owner, id, err := runtimeReservationScope(c, true)
	if err != nil {
		return handleError(c, err)
	}
	var input domain.RuntimeRenewInput
	if err = runtimeBody(c, &input, "fence", "checkout_request_id", "checkout_generation", "run_lease_seconds"); err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.RenewReservation(c.Request().Context(), owner, ws, c.Param("binding_id"), id, runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

func (h *RuntimeHandler) ReleaseReservation(c echo.Context) error {
	ws, owner, id, err := runtimeReservationScope(c, true)
	if err != nil {
		return handleError(c, err)
	}
	var input domain.RuntimeReleaseInput
	if err = runtimeBody(c, &input, "fence", "checkout_request_id", "checkout_generation", "stopped", "proof"); err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.ReleaseReservation(c.Request().Context(), owner, ws, c.Param("binding_id"), id, runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

func (h *RuntimeHandler) ListReservations(c echo.Context) error {
	ws, owner, _, err := runtimeReservationScope(c, false)
	if err != nil {
		return handleError(c, err)
	}
	var taskID *uuid.UUID
	if vals, ok := c.QueryParams()["task_id"]; ok {
		if len(vals) != 1 {
			return handleError(c, apierror.BadRequest("invalid task_id"))
		}
		id, parseErr := uuid.Parse(vals[0])
		if parseErr != nil || id == uuid.Nil {
			return handleError(c, apierror.BadRequest("invalid task_id"))
		}
		taskID = &id
	}
	items, err := h.repo.ListReservations(c.Request().Context(), owner, ws, c.Param("binding_id"), taskID, runtimeActor(c))
	if err != nil {
		return handleError(c, err)
	}
	if items == nil {
		items = []*domain.RuntimeReservation{}
	}
	return c.JSON(http.StatusOK, map[string]any{"items": items})
}

func (h *RuntimeHandler) GetReservation(c echo.Context) error {
	ws, owner, id, err := runtimeReservationScope(c, true)
	if err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.GetReservation(c.Request().Context(), owner, ws, c.Param("binding_id"), id, runtimeActor(c))
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

// Capacity is the read-only execution-state projection; it admits nothing.
func (h *RuntimeHandler) Capacity(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	var agent *uuid.UUID
	if raw := c.QueryParam("agent_id"); raw != "" {
		id, parseErr := uuid.Parse(raw)
		if parseErr != nil || id == uuid.Nil {
			return handleError(c, apierror.BadRequest("invalid agent_id"))
		}
		agent = &id
	}
	value, err := h.repo.Capacity(c.Request().Context(), ws, runtimeActor(c), agent)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

// RegisterExecutionInstance records a controller boot for execution
// telemetry and answers with its generation. It is not a controller claim and
// not a launch or checkout lease.
func (h *RuntimeHandler) RegisterExecutionInstance(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	var input domain.ExecutionInstanceRequest
	if err = runtimeBodyWith(c, domain.DecodeExecutionJSON, &input, "schema_version", "instance_id"); err != nil {
		return handleError(c, err)
	}
	value, err := h.repo.RegisterExecutionInstance(c.Request().Context(), ws, c.Param("controller_ref"), runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

// ReportExecutions stores one batch of observed attempts. Like every runtime
// answer it never authorizes a launch.
func (h *RuntimeHandler) ReportExecutions(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	var input domain.ExecutionReport
	if err = runtimeBodyWith(c, domain.DecodeExecutionJSON, &input, "schema_version", "instance_id", "generation", "sequence", "reported_at", "attempts"); err != nil {
		return handleError(c, err)
	}
	ack, err := h.repo.ReportExecutions(c.Request().Context(), ws, c.Param("controller_ref"), runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, ack)
}

// AgentExecutions is the scoped batch read: configured policy and observed
// attempts per project and agent, for the org chart and the agent detail.
func (h *RuntimeHandler) AgentExecutions(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	filter := repository.ExecutionFilter{Cursor: c.QueryParam("cursor")}
	for name, target := range map[string]**uuid.UUID{"project_id": &filter.ProjectID, "agent_id": &filter.AgentID} {
		if raw := c.QueryParam(name); raw != "" {
			id, perr := uuid.Parse(raw)
			if perr != nil || id == uuid.Nil {
				return handleError(c, apierror.BadRequest("invalid "+name))
			}
			*target = &id
		}
	}
	if raw := c.QueryParam("limit"); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n < 1 {
			return handleError(c, apierror.BadRequest("limit must be within 1..200"))
		}
		filter.Limit = n
	}
	value, err := h.repo.AgentExecutions(c.Request().Context(), ws, runtimeActor(c), filter)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}
