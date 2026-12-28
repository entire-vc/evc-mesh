package handler

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// MemoryReadOnlyChecker reports whether a workspace is in read-only mode.
type MemoryReadOnlyChecker = mw.WorkspaceReadOnlyReader

// MemoryHandler handles HTTP requests for agent persistent memory management.
type MemoryHandler struct {
	memoryService service.MemoryService
	docIndexer    *service.DocumentIndexer // optional; nil → doc-index endpoints answer 503
	members       repository.WorkspaceMemberRepository
	readOnly      MemoryReadOnlyChecker
	// agentRole resolves a calling agent's team-directory role for the archive
	// bar on workspace memories. Nil → agents are never curators (fail closed).
	agentRole func(ctx context.Context, agentID uuid.UUID) (string, error)
	// projectRole resolves the caller's project role for the archive rule.
	projectRole ProjectRoleLookup
}

// SetReadOnlyChecker wires workspace read-only enforcement for memory writes
// whose workspace ID is resolved from the request body or target memory row.
func (h *MemoryHandler) SetReadOnlyChecker(r MemoryReadOnlyChecker) { h.readOnly = r }

func (h *MemoryHandler) checkWorkspaceWritable(ctx context.Context, wsID uuid.UUID) error {
	if checkErr := mw.CheckWorkspaceWritable(ctx, h.readOnly, wsID); checkErr != nil {
		return checkErr
	}
	return nil
}

// SetAgentRoleLookup wires the directory-role lookup used by archive/unarchive.
func (h *MemoryHandler) SetAgentRoleLookup(f func(ctx context.Context, agentID uuid.UUID) (string, error)) {
	h.agentRole = f
}

// ProjectRoleLookup returns the caller's project_members role in a project ("" with
// no row). Exactly one of userID and agentID is set.
type ProjectRoleLookup func(ctx context.Context, projectID uuid.UUID, userID, agentID *uuid.UUID) (string, error)

// SetProjectRoleLookup wires the project-role lookup that keeps project viewers
// from archiving: project access alone is membership, archiving is a write.
func (h *MemoryHandler) SetProjectRoleLookup(f ProjectRoleLookup) { h.projectRole = f }

// ProjectMemberRoleFromDB is the production ProjectRoleLookup over project_members.
func ProjectMemberRoleFromDB(db sqlx.QueryerContext) ProjectRoleLookup {
	return func(ctx context.Context, projectID uuid.UUID, userID, agentID *uuid.UUID) (string, error) {
		var role string
		err := db.QueryRowxContext(ctx,
			`SELECT role::text FROM project_members WHERE project_id = $1 AND (user_id = $2 OR agent_id = $3) LIMIT 1`,
			projectID, userID, agentID).Scan(&role)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return role, err
	}
}

// NewMemoryHandler creates a new MemoryHandler with the given service.
// members is used to authorize a caller against a requested workspace; the
// memories table carries no RLS policy, so this handler is the only tenant
// boundary in front of it.
func NewMemoryHandler(ms service.MemoryService, members repository.WorkspaceMemberRepository) *MemoryHandler {
	return &MemoryHandler{memoryService: ms, members: members}
}

// rememberRequest is the JSON body for creating or updating a memory entry.
type rememberRequest struct {
	WorkspaceID  uuid.UUID          `json:"workspace_id"`
	ProjectID    *uuid.UUID         `json:"project_id,omitempty"`
	Key          string             `json:"key"`
	Content      string             `json:"content"`
	Scope        domain.MemoryScope `json:"scope"`
	Tags         []string           `json:"tags,omitempty"`
	Relevance    *float32           `json:"relevance,omitempty"`
	ExpiresAt    *string            `json:"expires_at,omitempty"` // RFC3339 string or Go duration
	SourceURL    *string            `json:"source_url,omitempty"`
	SourceTaskID *uuid.UUID         `json:"source_task_id,omitempty"` // Mesh task that produced this memory (Amendment 2/3)
	ThreadID     *string            `json:"thread_id,omitempty"`      // explicit thread override; auto-derived from source task when omitted

	// Reason is what this write is for — recorded on the revision so a future
	// reader can judge whether the memory still applies. Optional today;
	// rejected when empty once MESH_MEMORY_REQUIRE_REASON is on.
	Reason string `json:"reason,omitempty"`

	// ExpectedVersion makes the write conditional: it succeeds only if the
	// stored version still matches. Omit for last-write-wins, which stays the
	// default so existing callers are unaffected.
	ExpectedVersion *int `json:"expected_version,omitempty"`
}

// rememberResponse wraps the upserted memory with the operation outcome.
type rememberResponse struct {
	Memory  *domain.Memory `json:"memory"`
	Outcome string         `json:"outcome"` // "created" or "updated"
	// Version is the version this write produced. Pass it back as
	// expected_version to make a follow-up write conditional on nothing else
	// having changed in between.
	Version int `json:"version"`
	// EmbeddingPending is true when this write is not yet findable by dense/vector
	// recall (embedding happens asynchronously) — see RememberResult.EmbeddingPending.
	// Not omitempty: false is as meaningful as true here (e.g. no embedder configured).
	EmbeddingPending bool `json:"embedding_pending"`
	// Warning carries a non-fatal issue with an otherwise-successful write —
	// currently only "reason missing" under MESH_MEMORY_REQUIRE_REASON=warn.
	// omitempty so a clean write's JSON stays exactly as it was before this
	// field existed; existing callers that don't look for it are unaffected.
	Warning string `json:"warning,omitempty"`
	// Archived/Hint report a write that landed on a hand-archived memory: it
	// was updated and stays archived. Omitted otherwise.
	Archived bool   `json:"archived,omitempty"`
	Hint     string `json:"hint,omitempty"`
}

// listMemoriesQuery represents query params for listing memories.
type listMemoriesQuery struct {
	WorkspaceID       string `query:"workspace_id"`
	ProjectID         string `query:"project_id"`
	Scope             string `query:"scope"`
	Tags              string `query:"tags"`     // comma-separated, AND filter
	TagsAny           string `query:"tags_any"` // comma-separated, OR filter
	CreatedBy         string `query:"created_by"`
	SourceType        string `query:"source_type"`         // agent|human|system
	Since             string `query:"since"`               // RFC3339
	Until             string `query:"until"`               // RFC3339
	RelevanceMin      string `query:"relevance_min"`       // float
	MinImportance     string `query:"min_importance"`      // float; default 0.4 applied at service layer
	ApplyRecencyDecay string `query:"apply_recency_decay"` // bool
	OrderBy           string `query:"order_by"`
	IncludeExpired    string `query:"include_expired"`  // bool
	IncludeArchived   string `query:"include_archived"` // bool; default false — archived entries hidden
	Limit             string `query:"limit"`
	Offset            string `query:"offset"`
}

// searchMemoriesQuery represents query params for searching memories.
type searchMemoriesQuery struct {
	Q                 string `query:"q"`
	WorkspaceID       string `query:"workspace_id"`
	ProjectID         string `query:"project_id"`
	Scope             string `query:"scope"`
	Tags              string `query:"tags"`     // comma-separated, AND filter
	TagsAny           string `query:"tags_any"` // comma-separated, OR filter
	CreatedBy         string `query:"created_by"`
	SourceType        string `query:"source_type"` // agent|human|system
	Since             string `query:"since"`
	Until             string `query:"until"`
	RelevanceMin      string `query:"relevance_min"`
	MinImportance     string `query:"min_importance"` // float; default 0.4 applied at service layer
	ApplyRecencyDecay string `query:"apply_recency_decay"`
	RecencyWeight     string `query:"recency_weight"` // float [0,1]; 0 (default) = legacy FTS-only ordering
	OrderBy           string `query:"order_by"`
	HalfLifeDays      string `query:"half_life_days"` // float; overrides server default (30d)
	IncludeExpired    string `query:"include_expired"`
	ExcludeSuperseded string `query:"exclude_superseded"` // bool; default true at service layer
	Limit             string `query:"limit"`
	Offset            string `query:"offset"`
}

// setProjectKnowledgeRequest is the JSON body for writing a project knowledge entry.
type setProjectKnowledgeRequest struct {
	Key        string   `json:"key"`
	Value      string   `json:"value"`
	Category   string   `json:"category,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	SourceType string   `json:"source_type,omitempty"`
	SourceURL  *string  `json:"source_url,omitempty"`
}

// projectKnowledgeResponse is returned by GetProjectKnowledge.
type projectKnowledgeResponse struct {
	WorkspaceMemories []domain.Memory `json:"workspace_memories"`
	ProjectMemories   []domain.Memory `json:"project_memories"`
	TotalCount        int             `json:"total_count"`
	WorkspaceTotal    int64           `json:"workspace_total"`
	HasMore           bool            `json:"has_more"`
}

// Remember handles POST /api/v1/memories
// Creates or updates a memory entry.
func (h *MemoryHandler) Remember(c echo.Context) error {
	var req rememberRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	// Authorize the caller against the requested workspace. A client-supplied
	// workspace_id in the body is subject to the same check as the query param —
	// otherwise any agent key could write memories into another tenant.
	rawWS := ""
	if req.WorkspaceID != uuid.Nil {
		rawWS = req.WorkspaceID.String()
	}
	wsID, wsErr := h.requireWorkspaceID(c, rawWS)
	if wsErr != nil {
		return handleError(c, wsErr)
	}
	if roErr := h.checkWorkspaceWritable(c.Request().Context(), wsID); roErr != nil {
		return handleError(c, roErr)
	}
	req.WorkspaceID = wsID

	// The workspace check above does not cover a project or task named in the
	// body: MemoryService infers the memory's project from source_task_id. A
	// user token carries no workspace of its own, so the one just admitted from
	// the body is what those ids are held to.
	c.Set(mw.ContextKeyWorkspaceID, wsID)
	if !mw.IsAgent(c) {
		if userID, uerr := mw.GetUserID(c); uerr == nil {
			if role, rerr := h.members.GetRole(c.Request().Context(), wsID, userID); rerr == nil {
				c.Set(mw.ContextKeyWorkspaceRole, role)
			}
		}
	}
	if req.ProjectID != nil {
		if denied := mw.CheckProjectWrite(c, *req.ProjectID, apierror.NotFound("Project")); denied != nil {
			return c.JSON(denied.Code, denied)
		}
	}
	if req.SourceTaskID != nil {
		if denied := mw.CheckTaskWrite(c, *req.SourceTaskID, apierror.NotFound("Task")); denied != nil {
			return c.JSON(denied.Code, denied)
		}
	}

	// Determine actor from context.
	var agentID *uuid.UUID
	if agentIDVal := c.Get("agent_id"); agentIDVal != nil {
		if aid, ok := agentIDVal.(uuid.UUID); ok {
			agentID = &aid
		}
	}

	// Default scope to workspace when not provided.
	if req.Scope == "" {
		req.Scope = domain.ScopeWorkspace
	}

	// Determine source type from actor.
	sourceType := domain.SourceHuman
	if agentID != nil {
		sourceType = domain.SourceAgent
	}

	mem := &domain.Memory{
		WorkspaceID:  req.WorkspaceID,
		ProjectID:    req.ProjectID,
		AgentID:      agentID,
		Key:          req.Key,
		Content:      req.Content,
		Scope:        req.Scope,
		SourceType:   sourceType,
		SourceURL:    req.SourceURL,
		SourceTaskID: req.SourceTaskID,
		ThreadID:     req.ThreadID,
	}
	if len(req.Tags) > 0 {
		mem.Tags = req.Tags
	}
	if req.Relevance != nil {
		mem.Relevance = *req.Relevance
	}

	// Parse optional expires_at: accept RFC3339 timestamp or Go duration string.
	if req.ExpiresAt != nil && *req.ExpiresAt != "" {
		if t, parseErr := time.Parse(time.RFC3339, *req.ExpiresAt); parseErr == nil {
			mem.ExpiresAt = &t
		} else {
			// Try as a Go duration (e.g. "72h").
			if d, durErr := time.ParseDuration(*req.ExpiresAt); durErr == nil {
				t2 := time.Now().Add(d)
				mem.ExpiresAt = &t2
			} else {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid expires_at: must be RFC3339 timestamp or Go duration"))
			}
		}
	}

	result, err := h.memoryService.Remember(c.Request().Context(), mem, domain.MemoryWriteIntent{
		Reason:          req.Reason,
		ExpectedVersion: req.ExpectedVersion,
		ActorAgentID:    mem.AgentID,
	}, agentMemoryProjectWrites(c)...)
	if err != nil {
		// A lost conditional write is 409, not 500: the request was well-formed
		// and the server is healthy — someone else simply got there first. The
		// body names both versions so the caller can re-read and re-apply
		// without a second round trip to find out what it lost to.
		var conflict *domain.MemoryVersionConflictError
		if errors.As(err, &conflict) {
			return c.JSON(http.StatusConflict, echo.Map{
				"error":            conflict.Error(),
				"error_code":       apierror.CodeConflict,
				"key":              conflict.Key,
				"expected_version": conflict.Expected,
				"actual_version":   conflict.Actual,
			})
		}
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, rememberResponse{
		Memory:           mem,
		Outcome:          result.Outcome,
		Version:          result.Version,
		EmbeddingPending: result.EmbeddingPending,
		Warning:          result.Warning,
		Archived:         result.Archived,
		Hint:             result.Hint,
	})
}

// List handles GET /api/v1/memories
// Returns memories filtered by workspace, project, scope, tags, dates, and relevance.
// Supports pagination via limit/offset.
func (h *MemoryHandler) List(c echo.Context) error {
	var q listMemoriesQuery
	if err := c.Bind(&q); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid query parameters"))
	}

	wsID, err := h.requireWorkspaceID(c, q.WorkspaceID)
	if err != nil {
		return handleError(c, err)
	}

	filter := domain.MemoryListFilter{
		WorkspaceID: wsID,
		Scope:       q.Scope,
		OrderBy:     q.OrderBy,
	}

	if q.ProjectID != "" {
		pid, parseErr := uuid.Parse(q.ProjectID)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid project_id"))
		}
		filter.ProjectID = &pid
	}
	if q.CreatedBy != "" {
		cid, parseErr := uuid.Parse(q.CreatedBy)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid created_by"))
		}
		filter.CreatedBy = &cid
	}
	if q.SourceType != "" {
		st := domain.MemorySourceType(q.SourceType)
		if !st.IsValid() {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid source_type: must be agent, human, or system"))
		}
		filter.SourceType = st
	}
	if q.Since != "" {
		t, parseErr := time.Parse(time.RFC3339, q.Since)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid since: must be RFC3339"))
		}
		filter.Since = &t
	}
	if q.Until != "" {
		t, parseErr := time.Parse(time.RFC3339, q.Until)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid until: must be RFC3339"))
		}
		filter.Until = &t
	}
	if q.RelevanceMin != "" {
		f, parseErr := strconv.ParseFloat(q.RelevanceMin, 32)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid relevance_min"))
		}
		rf := float32(f)
		filter.RelevanceMin = &rf
	}
	if q.MinImportance != "" {
		f, parseErr := strconv.ParseFloat(q.MinImportance, 32)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid min_importance"))
		}
		mf := float32(f)
		filter.MinImportance = &mf
	}
	// Read every occurrence, not just the bound first one — see queryTagList.
	filter.Tags = queryTagList(c, "tags")
	filter.TagsAny = queryTagList(c, "tags_any")
	filter.IncludeExpired = q.IncludeExpired == "true" || q.IncludeExpired == "1"
	filter.IncludeArchived = q.IncludeArchived == "true" || q.IncludeArchived == "1"
	filter.ApplyDecay = q.ApplyRecencyDecay == "true" || q.ApplyRecencyDecay == "1"
	if filter.ApplyDecay && filter.OrderBy == "" {
		filter.OrderBy = domain.OrderByDecayedRelevanceDesc
	}

	filter.Limit = 20
	if q.Limit != "" {
		if l, parseErr := strconv.Atoi(q.Limit); parseErr == nil && l > 0 {
			filter.Limit = l
		}
	}
	if q.Offset != "" {
		if o, parseErr := strconv.Atoi(q.Offset); parseErr == nil && o >= 0 {
			filter.Offset = o
		}
	}

	result, err := h.memoryService.ListMemories(c.Request().Context(), filter)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"items":         result.Items,
		"total":         result.Total,
		"limit":         result.Limit,
		"offset":        result.Offset,
		"decay_applied": result.DecayApplied,
	})
}

// Search handles GET /api/v1/memories/search
// Full-text search across memories with optional extended filters.
func (h *MemoryHandler) Search(c echo.Context) error {
	return h.search(c, false)
}

// FinalRecall handles GET /api/v1/memories/recall-final/v1. A missing capability
// fails closed, including when a legacy MemoryService implementation is injected.
func (h *MemoryHandler) FinalRecall(c echo.Context) error {
	return h.search(c, true)
}

func (h *MemoryHandler) search(c echo.Context, final bool) error {
	var q searchMemoriesQuery
	if err := c.Bind(&q); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid query parameters"))
	}

	if q.Q == "" {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
			"q": "search query is required",
		}))
	}

	wsID, err := h.requireWorkspaceID(c, q.WorkspaceID)
	if err != nil {
		return handleError(c, err)
	}

	var projID uuid.UUID
	if q.ProjectID != "" {
		pid, parseErr := uuid.Parse(q.ProjectID)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid project_id"))
		}
		projID = pid
	}

	// Read every occurrence, not just the bound first one — see queryTagList.
	tags := queryTagList(c, "tags")
	tagsAny := queryTagList(c, "tags_any")

	limit := 20
	if q.Limit != "" {
		if l, parseErr := strconv.Atoi(q.Limit); parseErr == nil && l > 0 {
			limit = l
		}
	}
	offset := 0
	if q.Offset != "" {
		if o, parseErr := strconv.Atoi(q.Offset); parseErr == nil && o >= 0 {
			offset = o
		}
	}

	// ExcludeSuperseded defaults to true; pass exclude_superseded=false to include superseded.
	excludeSuperseded := q.ExcludeSuperseded != "false" && q.ExcludeSuperseded != "0"

	opts := domain.RecallOpts{
		Query:             q.Q,
		WorkspaceID:       wsID,
		ProjectID:         projID,
		DocViewer:         docViewerFromContext(c),
		Scope:             domain.MemoryScope(q.Scope),
		Tags:              tags,
		TagsAny:           tagsAny,
		IncludeExpired:    q.IncludeExpired == "true" || q.IncludeExpired == "1",
		IncludeArchived:   c.QueryParam("include_archived") == "true" || c.QueryParam("include_archived") == "1",
		ExcludeSuperseded: excludeSuperseded,
		OrderBy:           q.OrderBy,
		ApplyDecay:        q.ApplyRecencyDecay == "true" || q.ApplyRecencyDecay == "1",
		Limit:             limit,
		Offset:            offset,
	}

	if q.CreatedBy != "" {
		cid, parseErr := uuid.Parse(q.CreatedBy)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid created_by"))
		}
		opts.CreatedBy = &cid
	}
	if q.SourceType != "" {
		st := domain.MemorySourceType(q.SourceType)
		if !st.IsValid() {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid source_type: must be agent, human, or system"))
		}
		opts.SourceType = st
	}
	if q.Since != "" {
		t, parseErr := time.Parse(time.RFC3339, q.Since)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid since: must be RFC3339"))
		}
		opts.Since = &t
	}
	if q.Until != "" {
		t, parseErr := time.Parse(time.RFC3339, q.Until)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid until: must be RFC3339"))
		}
		opts.Until = &t
	}
	if q.RelevanceMin != "" {
		f, parseErr := strconv.ParseFloat(q.RelevanceMin, 32)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid relevance_min"))
		}
		rf := float32(f)
		opts.RelevanceMin = &rf
	}
	if q.MinImportance != "" {
		f, parseErr := strconv.ParseFloat(q.MinImportance, 32)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid min_importance"))
		}
		mf := float32(f)
		opts.MinImportance = &mf
	}
	if q.RecencyWeight != "" {
		f, parseErr := strconv.ParseFloat(q.RecencyWeight, 64)
		if parseErr != nil || f < 0 || f > 1 {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid recency_weight: must be a number in [0,1]"))
		}
		opts.RecencyWeight = f
	}
	if q.HalfLifeDays != "" {
		f, parseErr := strconv.ParseFloat(q.HalfLifeDays, 64)
		if parseErr != nil || f < 1 || f > 365 {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid half_life_days: must be a number in [1,365]"))
		}
		opts.HalfLifeDays = f
	}

	if final {
		for name, value := range map[string]*float32{"min_importance": opts.MinImportance, "relevance_min": opts.RelevanceMin} {
			if value != nil && (math.IsNaN(float64(*value)) || math.IsInf(float64(*value), 0) || *value < 0 || *value > 1) {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid "+name))
			}
		}
		if math.IsNaN(opts.RecencyWeight) || math.IsInf(opts.RecencyWeight, 0) || math.IsNaN(opts.HalfLifeDays) || math.IsInf(opts.HalfLifeDays, 0) {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("non-finite recall parameter"))
		}
		for name, target := range map[string]*bool{"include_expired": &opts.IncludeExpired, "exclude_superseded": &opts.ExcludeSuperseded, "apply_recency_decay": &opts.ApplyDecay} {
			if raw := c.QueryParam(name); raw != "" {
				value, parseErr := strconv.ParseBool(raw)
				if parseErr != nil {
					return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid "+name))
				}
				*target = value
			}
		}
		if q.Limit != "" {
			n, e := strconv.Atoi(q.Limit)
			if e != nil || n < 1 || n > 50 {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid final recall limit"))
			}
			opts.Limit = n
		}
		if q.Offset != "" {
			n, e := strconv.Atoi(q.Offset)
			if e != nil || n < 0 || n > 150 {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid final recall offset"))
			}
			opts.Offset = n
		}
		if opts.Scope != "" && opts.Scope != domain.ScopeAgent && opts.Scope != domain.ScopeProject && opts.Scope != domain.ScopeWorkspace {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid scope"))
		}
		graph := false
		if raw := c.QueryParam("graph"); raw != "" {
			var e error
			graph, e = strconv.ParseBool(raw)
			if e != nil {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid graph"))
			}
		}
		if raw := c.QueryParam("include_archived"); raw != "" {
			var e error
			opts.IncludeArchived, e = strconv.ParseBool(raw)
			if e != nil {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid include_archived"))
			}
		}
		ms, ok := h.memoryService.(service.FinalRecallService)
		if !ok {
			return c.JSON(http.StatusServiceUnavailable, apierror.ServiceUnavailable("final recall v1 is unavailable"))
		}
		result, e := ms.FinalRecall(c.Request().Context(), domain.FinalRecallOpts{RecallOpts: opts, Graph: graph})
		if e != nil {
			return handleError(c, e)
		}
		for i := range result.Items {
			result.Items[i].Source = domain.ReadSourceOf(result.Items[i].SourceType, result.Items[i].Scope)
		}
		return c.JSON(http.StatusOK, map[string]any{
			"final_recall_version": 1, "items": result.Items, "total": len(result.Items), "limit": opts.Limit, "offset": opts.Offset,
			"candidate_limit": result.CandidateLimit, "graph_boost_count": result.GraphBoostCount,
			"search_mode": string(result.Stats.Mode), "degraded": result.Stats.Mode.Degraded(), "dense_rows": result.Stats.DenseRows, "sparse_rows": result.Stats.SparseRows,
		})
	}
	results, stats, err := h.memoryService.RecallWithStats(c.Request().Context(), opts)
	if err != nil {
		return handleError(c, err)
	}
	for i := range results {
		results[i].Source = domain.ReadSourceOf(results[i].SourceType, results[i].Scope)
	}

	// search_mode / degraded / dense_rows / sparse_rows are ADDITIVE —
	// items/total/limit/offset keep their exact shape, and every existing client
	// (SDK, MCP passthrough) ignores the new keys. They exist so a caller can
	// tell a degraded recall from a healthy one: the embedder failing is a silent
	// 200 otherwise.
	//
	// dense_rows is here because search_mode alone was not enough. "hybrid" means
	// the dense arm RAN — embed OK, VectorSearch returned no error — and says
	// nothing about whether it matched a single row. When the chunked-embed write
	// path left every new memory with a NULL embedding, VectorSearch matched
	// nothing corpus-wide and this endpoint reported `search_mode: hybrid`,
	// `degraded: false` on a recall served entirely by BM25. dense_rows == 0 next
	// to `hybrid` is that state, stated in the envelope instead of inferred.
	return c.JSON(http.StatusOK, map[string]interface{}{
		"items":       results,
		"total":       len(results),
		"limit":       limit,
		"offset":      offset,
		"search_mode": string(stats.Mode),
		"degraded":    stats.Mode.Degraded(),
		"dense_rows":  stats.DenseRows,
		"sparse_rows": stats.SparseRows,
	})
}

// SetProjectKnowledge handles POST /api/v1/projects/:proj_id/knowledge
// Upserts a project-scoped knowledge entry by key.
func (h *MemoryHandler) SetProjectKnowledge(c echo.Context) error {
	projIDStr := c.Param("proj_id")
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid proj_id"))
	}

	wsID, wsErr := h.requireWorkspaceID(c, "")
	if wsErr != nil {
		return handleError(c, wsErr)
	}

	var req setProjectKnowledgeRequest
	if bindErr := c.Bind(&req); bindErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	// Determine actor from context.
	var agentID *uuid.UUID
	if agentIDVal := c.Get("agent_id"); agentIDVal != nil {
		if aid, ok := agentIDVal.(uuid.UUID); ok {
			agentID = &aid
		}
	}

	input := service.SetProjectKnowledgeInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		AgentID:     agentID,
		Key:         req.Key,
		Value:       req.Value,
		Category:    req.Category,
		Tags:        req.Tags,
		SourceType:  req.SourceType,
		SourceURL:   req.SourceURL,
	}

	mem, outcome, err := h.memoryService.SetProjectKnowledge(c.Request().Context(), input)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, rememberResponse{
		Memory:  mem,
		Outcome: outcome,
	})
}

// GetByID handles GET /api/v1/memories/:id
func (h *MemoryHandler) GetByID(c echo.Context) error {
	idStr := c.Param("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid memory id"))
	}

	mem, err := h.memoryService.GetByID(c.Request().Context(), id)
	if err != nil {
		return handleError(c, err)
	}

	// The memory is addressed by primary key alone, so nothing above has scoped
	// it to a workspace. Deny unless the caller belongs to the owning workspace —
	// as 404, so this cannot be used to probe which memory IDs exist.
	if mem == nil || !h.workspaceAllowed(c, mem.WorkspaceID) {
		return handleError(c, apierror.NotFound("Memory"))
	}

	// Only this authorized, explicit read counts as access; the same lookup
	// above is used by service reads and must remain free of side effects.
	if access, ok := h.memoryService.(service.MemoryAccessService); ok {
		access.TouchMemoryAccess(c.Request().Context(), []uuid.UUID{mem.ID})
	}

	return c.JSON(http.StatusOK, mem)
}

// Revisions handles GET /api/v1/memories/:id/revisions
//
// Without this route the history is written and unreadable — the revision rows
// would exist, and no caller could see what a memory used to assert or why it
// changed, which is the whole point of keeping them.
//
// Authorization reads workspace_id off the revision rows themselves (migration
// 20260821005), NOT off the live `memories` row via GetByID. The live row is
// exactly what a `forget` removes, so a GetByID-based check 404s precisely for
// the memories this endpoint exists to serve history for — the audit trail was
// written and had no reader (b043153b). Every revision row, past or future,
// carries the workspace it belongs to independently of whether the memory it
// describes still exists.
func (h *MemoryHandler) Revisions(c echo.Context) error {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid memory id"))
	}

	limit := 50
	if raw := c.QueryParam("limit"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 {
			limit = n
		}
	}

	revs, err := h.memoryService.ListRevisions(c.Request().Context(), id, limit)
	if err != nil {
		return handleError(c, err)
	}

	if len(revs) > 0 {
		// The one workspace-authorization signal we have is missing or belongs
		// to someone else: 404, not 403 — matching GetByID, so this cannot be
		// used to probe which ids exist. A nil WorkspaceID (a revision from
		// before 20260821005 whose memory was already forgotten by the time it
		// ran) fails closed rather than being treated as "no owner, so allow":
		// an audit row we cannot attribute to a workspace must not be handed to
		// an arbitrary caller just because it predates the fix.
		if revs[0].WorkspaceID == nil || !h.workspaceAllowed(c, *revs[0].WorkspaceID) {
			return handleError(c, apierror.NotFound("Memory"))
		}
	} else {
		// No revision rows at all: either this memory predates the versioning
		// migration and has never been written to since (a live memory can
		// genuinely have zero history), or the id doesn't exist at all. The
		// revisions table has no signal to authorize against either way, so
		// fall back to the live row exactly as this endpoint did before
		// 20260821005 — this is the one case that fallback is still correct
		// for, since there is no forget involved.
		mem, err := h.memoryService.GetByID(c.Request().Context(), id)
		if err != nil {
			return handleError(c, err)
		}
		if mem == nil || !h.workspaceAllowed(c, mem.WorkspaceID) {
			return handleError(c, apierror.NotFound("Memory"))
		}
	}

	if revs == nil {
		revs = []domain.MemoryRevision{}
	}
	return c.JSON(http.StatusOK, echo.Map{"items": revs, "count": len(revs)})
}

// Delete handles DELETE /api/v1/memories/:id
func (h *MemoryHandler) Delete(c echo.Context) error {
	idStr := c.Param("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid memory id"))
	}

	// Resolve the owning workspace before any delete decision: the memory is
	// addressed by primary key alone, so without this a caller could delete
	// another tenant's memory. Reported as 404 to avoid an existence oracle.
	target, err := h.memoryService.GetByID(c.Request().Context(), id)
	if err != nil {
		return handleError(c, err)
	}
	if target == nil || !h.workspaceAllowed(c, target.WorkspaceID) {
		return handleError(c, apierror.NotFound("Memory"))
	}
	if roErr := h.checkWorkspaceWritable(c.Request().Context(), target.WorkspaceID); roErr != nil {
		return handleError(c, roErr)
	}

	if mw.IsAgent(c) && target.ProjectID != nil {
		c.Set(mw.ContextKeyWorkspaceID, target.WorkspaceID)
		if denied := mw.CheckProjectWrite(c, *target.ProjectID, apierror.NotFound("Memory")); denied != nil {
			return c.JSON(denied.Code, denied)
		}
	}

	// Determine actor and admin status.
	//
	// Admin comes from the caller's workspace_members role on the memory's OWNING
	// workspace. The role is resolved here rather than in auth middleware because
	// it is per-workspace, and a user JWT carries no workspace — the workspace is
	// only known once the target memory is loaded, above.
	//
	// Agents are never admins: an agent may only delete memories it created.
	var agentID *uuid.UUID
	isAdmin := false

	if agentIDVal := c.Get("agent_id"); agentIDVal != nil {
		if aid, ok := agentIDVal.(uuid.UUID); ok {
			agentID = &aid
		}
	}

	if agentID == nil {
		userID, err := mw.GetUserID(c)
		if err != nil {
			return handleError(c, apierror.NotFound("Memory"))
		}
		// workspaceAllowed above already proved membership; read the role itself to
		// decide admin. Fail closed — an unresolvable role is not an admin.
		role, err := h.members.GetRole(c.Request().Context(), target.WorkspaceID, userID)
		if err != nil {
			return handleError(c, apierror.NotFound("Memory"))
		}
		isAdmin = role == domain.RoleOwner || role == domain.RoleAdmin
	}

	if err := h.memoryService.Forget(c.Request().Context(), id, agentID, isAdmin, c.QueryParam("reason")); err != nil {
		return handleError(c, err)
	}

	return c.NoContent(http.StatusNoContent)
}

// archiveMemoryRequest is the body of POST /memories/:id/archive and /unarchive.
type archiveMemoryRequest struct {
	Reason string `json:"reason"`
}

// Archive handles POST /api/v1/memories/:id/archive: take a memory out of
// default recall and get_memory without deleting it. The reason is recorded on
// a new revision. See authorizeMemoryArchive for who may do it.
func (h *MemoryHandler) Archive(c echo.Context) error { return h.setArchived(c, true) }

// Unarchive handles POST /api/v1/memories/:id/unarchive.
func (h *MemoryHandler) Unarchive(c echo.Context) error { return h.setArchived(c, false) }

func (h *MemoryHandler) setArchived(c echo.Context, archived bool) error {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid memory id"))
	}
	var req archiveMemoryRequest
	if berr := c.Bind(&req); berr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}
	svc, ok := h.memoryService.(service.MemoryArchiveService)
	if !ok {
		return c.JSON(http.StatusServiceUnavailable, apierror.ServiceUnavailable("memory archive is unavailable"))
	}
	ctx := c.Request().Context()

	// Addressed by primary key: hold it to the caller's workspace first, as 404.
	target, err := h.memoryService.GetByID(ctx, id)
	if err != nil {
		return handleError(c, err)
	}
	if target == nil || !h.workspaceAllowed(c, target.WorkspaceID) {
		return handleError(c, apierror.NotFound("Memory"))
	}
	if roErr := h.checkWorkspaceWritable(ctx, target.WorkspaceID); roErr != nil {
		return handleError(c, roErr)
	}

	// The project rule reads the workspace off the request; a user token has
	// none of its own, so pin it to the memory's (membership proven above).
	c.Set(mw.ContextKeyWorkspaceID, target.WorkspaceID)
	var actor service.MemoryArchiveActor
	actor.MayWriteProject = func(pid uuid.UUID) bool { return h.mayWriteProject(c, pid, actor) }
	if mw.IsAgent(c) {
		if aid, ok := c.Get("agent_id").(uuid.UUID); ok {
			actor.AgentID = &aid
			if h.agentRole != nil {
				if role, rerr := h.agentRole(ctx, aid); rerr == nil {
					actor.AgentRole = role
				}
			}
		}
		if actor.AgentID == nil {
			return handleError(c, apierror.Forbidden("agent identity is missing"))
		}
	} else {
		userID, uerr := mw.GetUserID(c)
		if uerr != nil {
			return handleError(c, apierror.NotFound("Memory"))
		}
		role, rerr := h.members.GetRole(ctx, target.WorkspaceID, userID)
		if rerr != nil {
			return handleError(c, apierror.NotFound("Memory"))
		}
		actor.UserID = &userID
		actor.UserRole = role
		c.Set(mw.ContextKeyWorkspaceRole, role)
	}

	res, err := svc.SetMemoryArchived(ctx, id, archived, req.Reason, actor)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, echo.Map{
		"memory":           res.Memory,
		"archived":         res.Memory.Archived,
		"changed":          res.Changed,
		"revision_id":      res.RevisionID,
		"revision_version": res.RevisionVersion,
	})
}

// mayWriteProject is the project half of the archive rule: the caller reaches
// the project (membership, or the workspace owner/admin bypass for a user) and is
// not a project viewer. A missing or failing role lookup refuses.
func (h *MemoryHandler) mayWriteProject(c echo.Context, pid uuid.UUID, actor service.MemoryArchiveActor) bool {
	if !mw.MayAccessProject(c, pid) {
		return false
	}
	if actor.AgentID == nil && (actor.UserRole == domain.RoleOwner || actor.UserRole == domain.RoleAdmin) {
		return true
	}
	if h.projectRole == nil {
		return false
	}
	role, err := h.projectRole(c.Request().Context(), pid, actor.UserID, actor.AgentID)
	return err == nil && role != domain.ProjectRoleViewer
}

// ByKey handles GET /api/v1/memories/by-key?key=&scope=&project_id=&include_archived=&include_expired=
//
// The exact-key read behind get_memory. get_memory used to page through the
// full-text search and pick the matching key, which could never return an
// archived or expired entry whatever flag the caller passed.
func (h *MemoryHandler) ByKey(c echo.Context) error {
	svc, ok := h.memoryService.(service.MemoryArchiveService)
	if !ok {
		return c.JSON(http.StatusServiceUnavailable, apierror.ServiceUnavailable("memory key lookup is unavailable"))
	}
	wsID, err := h.requireWorkspaceID(c, c.QueryParam("workspace_id"))
	if err != nil {
		return handleError(c, err)
	}
	lookup := domain.MemoryKeyLookup{WorkspaceID: wsID, Key: strings.TrimSpace(c.QueryParam("key"))}
	if lookup.Key == "" {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{"key": "key is required"}))
	}
	switch sc := c.QueryParam("scope"); sc {
	case "", "all":
	case string(domain.ScopeAgent), string(domain.ScopeProject), string(domain.ScopeWorkspace):
		lookup.Scope = domain.MemoryScope(sc)
	default:
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid scope"))
	}
	if raw := c.QueryParam("project_id"); raw != "" {
		pid, perr := uuid.Parse(raw)
		if perr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid project_id"))
		}
		lookup.ProjectID = &pid
	}
	for name, target := range map[string]*bool{"include_archived": &lookup.IncludeArchived, "include_expired": &lookup.IncludeExpired} {
		if raw := c.QueryParam(name); raw != "" {
			v, perr := strconv.ParseBool(raw)
			if perr != nil {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid "+name))
			}
			*target = v
		}
	}
	if raw := c.QueryParam("limit"); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n < 1 || n > 100 {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid limit"))
		}
		lookup.Limit = n
	}
	items, err := svc.ListMemoriesByKey(c.Request().Context(), lookup)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, echo.Map{"items": items, "total": len(items)})
}

// GetProjectKnowledge handles GET /api/v1/projects/:proj_id/knowledge
// Returns workspace-level (paginated) and project-level memories for a project.
//
// Query params:
//   - limit int (default 100, max 500) — applied to both tiers
//   - offset int (default 0)
//   - min_importance float64 (default 0) — workspace-tier filter only
//   - tags_any string comma-separated — workspace-tier OR tag filter only
//   - include_superseded bool (default false) — both tiers; when false, entries whose
//     status is 'superseded' are left out so a lane prompt never carries a replaced decision
func (h *MemoryHandler) GetProjectKnowledge(c echo.Context) error {
	projIDStr := c.Param("proj_id")
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid proj_id"))
	}

	wsID, wsErr := h.requireWorkspaceID(c, "")
	if wsErr != nil {
		return handleError(c, wsErr)
	}

	// Parse pagination query params for the workspace tier.
	limit := 100
	if raw := c.QueryParam("limit"); raw != "" {
		if v, parseErr := strconv.Atoi(raw); parseErr == nil && v > 0 && v <= 500 {
			limit = v
		}
	}
	offset := 0
	if raw := c.QueryParam("offset"); raw != "" {
		if v, parseErr := strconv.Atoi(raw); parseErr == nil && v >= 0 {
			offset = v
		}
	}
	var minImportance *float32
	if raw := c.QueryParam("min_importance"); raw != "" {
		if v, parseErr := strconv.ParseFloat(raw, 32); parseErr == nil {
			f := float32(v)
			minImportance = &f
		}
	}
	var tagsAny []string
	if raw := c.QueryParam("tags_any"); raw != "" {
		for _, t := range strings.Split(raw, ",") {
			if t = strings.TrimSpace(t); t != "" {
				tagsAny = append(tagsAny, t)
			}
		}
	}

	includeSuperseded := false
	if _, present := c.QueryParams()["include_superseded"]; present {
		v, parseErr := strconv.ParseBool(c.QueryParam("include_superseded"))
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid include_superseded"))
		}
		includeSuperseded = v
	}

	wsFilter := domain.MemoryListFilter{
		Limit:             limit,
		Offset:            offset,
		MinImportance:     minImportance,
		TagsAny:           tagsAny,
		ExcludeSuperseded: !includeSuperseded,
	}

	// Project-scoped memories — same limit as workspace tier, no importance filter (they are curated).
	projFilter := domain.MemoryListFilter{Limit: limit, Offset: offset, ExcludeSuperseded: !includeSuperseded}
	projectMemories, projTotal, err := h.memoryService.GetProjectKnowledge(c.Request().Context(), wsID, &projID, projFilter)
	if err != nil {
		return handleError(c, err)
	}

	// Workspace-tier memories — paginated with full filter.
	allWS, wsTotal, err := h.memoryService.GetProjectKnowledge(c.Request().Context(), wsID, nil, wsFilter)
	if err != nil {
		return handleError(c, err)
	}

	// Retain only workspace-scoped entries to avoid duplicating project memories.
	var wsOnly []domain.Memory
	for _, m := range allWS {
		if m.Scope == domain.ScopeWorkspace {
			wsOnly = append(wsOnly, m)
		}
	}

	return c.JSON(http.StatusOK, projectKnowledgeResponse{
		WorkspaceMemories: wsOnly,
		ProjectMemories:   projectMemories,
		TotalCount:        len(wsOnly) + len(projectMemories),
		WorkspaceTotal:    wsTotal,
		HasMore:           wsTotal > int64(offset+limit) || projTotal > int64(offset+limit),
	})
}

// ExportMemories handles GET /api/v1/memories/export
// Returns a YAML file containing all memories for the given workspace (optionally filtered by project).
func (h *MemoryHandler) ExportMemories(c echo.Context) error {
	wsIDStr := c.QueryParam("workspace_id")
	wsID, err := h.requireWorkspaceID(c, wsIDStr)
	if err != nil {
		return handleError(c, err)
	}

	var projID *uuid.UUID
	if pidStr := c.QueryParam("project_id"); pidStr != "" {
		pid, parseErr := uuid.Parse(pidStr)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid project_id"))
		}
		projID = &pid
	}

	data, err := h.memoryService.ExportMemories(c.Request().Context(), wsID, projID)
	if err != nil {
		return handleError(c, err)
	}

	c.Response().Header().Set("Content-Disposition", "attachment; filename=memories.yaml")
	return c.Blob(http.StatusOK, "application/x-yaml", data)
}

// agentMemoryProjectWrites covers destinations resolved inside the memory service.
func agentMemoryProjectWrites(c echo.Context) []service.MemoryProjectWriteCheck {
	if !mw.IsAgent(c) {
		return nil
	}
	return []service.MemoryProjectWriteCheck{func(projectID uuid.UUID) error {
		if denied := mw.CheckProjectWrite(c, projectID, apierror.NotFound("Project")); denied != nil {
			return denied
		}
		return nil
	}}
}

// ImportMemories handles POST /api/v1/memories/import
// Accepts a YAML body matching the export format and upserts each memory.
func (h *MemoryHandler) ImportMemories(c echo.Context) error {
	wsIDStr := c.QueryParam("workspace_id")
	wsID, err := h.requireWorkspaceID(c, wsIDStr)
	if err != nil {
		return handleError(c, err)
	}
	if roErr := h.checkWorkspaceWritable(c.Request().Context(), wsID); roErr != nil {
		return handleError(c, roErr)
	}

	body := c.Request().Body
	if body == nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("request body is required"))
	}
	defer func() { _ = body.Close() }()

	// Read the raw YAML body (limit to 10 MB to prevent abuse).
	const maxSize = 10 * 1024 * 1024
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)
	for {
		n, readErr := body.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if readErr != nil {
			break
		}
		if len(buf) > maxSize {
			return c.JSON(http.StatusRequestEntityTooLarge, apierror.BadRequest("request body too large"))
		}
	}

	c.Set(mw.ContextKeyWorkspaceID, wsID)
	count, err := h.memoryService.ImportMemories(c.Request().Context(), wsID, buf, agentMemoryProjectWrites(c)...)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, map[string]int{"imported": count})
}

// Reindex handles POST /api/v1/memories/reindex
// Triggers batch embedding for all memories without an embedding vector.
func (h *MemoryHandler) Reindex(c echo.Context) error {
	wsIDStr := c.QueryParam("workspace_id")
	wsID, err := h.requireWorkspaceID(c, wsIDStr)
	if err != nil {
		return handleError(c, err)
	}

	count, err := h.memoryService.BatchEmbed(c.Request().Context(), wsID)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, map[string]int{"reindexed": count})
}

// BackfillChunks handles POST /api/v1/memories/backfill-chunks
// Processes up to `limit` (default 100) memories in the workspace that have no memory_chunks
// rows yet through the chunked embed path (ADR-0002). Idempotent and resumable:
// call repeatedly until the response's "chunked" count is 0 — a memory chunked by an earlier
// call is excluded from the next call's selection automatically.
//
// Deliberately a separate endpoint from Reindex/BatchEmbed: that one selects on
// embedding_model mismatch (for provider/model switches), which would never select a memory
// already carrying the CURRENT model's watermark from before chunking existed.
func (h *MemoryHandler) BackfillChunks(c echo.Context) error {
	wsIDStr := c.QueryParam("workspace_id")
	wsID, err := h.requireWorkspaceID(c, wsIDStr)
	if err != nil {
		return handleError(c, err)
	}

	limit := 0 // BackfillChunks defaults this to 100 when <= 0
	if l := c.QueryParam("limit"); l != "" {
		if n, convErr := strconv.Atoi(l); convErr == nil {
			limit = n
		}
	}

	count, err := h.memoryService.BackfillChunks(c.Request().Context(), wsID, limit)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, map[string]int{"chunked": count})
}

// RechunkStale handles POST /api/v1/memories/rechunk-stale
// Re-embeds up to `limit` (default 100) memories in the workspace whose chunk offsets no
// longer index their content — the corpus embedded before #494, when the composite
// key+content+tags string was chunked as a whole instead of content alone.
//
// A third repair endpoint alongside Reindex and BackfillChunks because neither of those can
// see these rows: they already have chunks, and those chunks already carry the current
// model's name. Call repeatedly until "remaining" is 0 — and drive the loop on "remaining"
// (a direct count of the damaged population), not on "rechunked" (how many this call
// processed). Those two are reported separately so that a selector which stops matching its
// patients shows up as a healthy "rechunked" next to a "remaining" that will not fall.
func (h *MemoryHandler) RechunkStale(c echo.Context) error {
	wsIDStr := c.QueryParam("workspace_id")
	wsID, err := h.requireWorkspaceID(c, wsIDStr)
	if err != nil {
		return handleError(c, err)
	}

	limit := 0 // RechunkStale defaults this to 100 when <= 0
	if l := c.QueryParam("limit"); l != "" {
		if n, convErr := strconv.Atoi(l); convErr == nil {
			limit = n
		}
	}

	processed, remaining, err := h.memoryService.RechunkStale(c.Request().Context(), wsID, limit)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, map[string]int{"rechunked": processed, "remaining": remaining})
}

// FindRelated handles GET /api/v1/memories/:id/related
// Returns memories related to the given memory ID via full-text search.
func (h *MemoryHandler) FindRelated(c echo.Context) error {
	idStr := c.Param("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid memory id"))
	}

	limit := 5
	if limitStr := c.QueryParam("limit"); limitStr != "" {
		if l, parseErr := strconv.Atoi(limitStr); parseErr == nil && l > 0 {
			limit = l
		}
	}

	// The seed memory is addressed by primary key alone, and FindRelated searches
	// the SEED's workspace — not the caller's. Without this gate any valid key
	// reads any workspace's memories through a foreign seed ID. Reported as 404
	// to avoid an existence oracle, matching GetByID/Delete.
	seed, err := h.memoryService.GetByID(c.Request().Context(), id)
	if err != nil {
		return handleError(c, err)
	}
	if seed == nil || !h.workspaceAllowed(c, seed.WorkspaceID) {
		return handleError(c, apierror.NotFound("Memory"))
	}

	results, err := h.memoryService.FindRelated(c.Request().Context(), id, limit)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"items": results,
	})
}

// splitCSV parses a comma-separated query param into a slice, trimming whitespace and
// dropping empty entries. Returns nil for an empty string so callers get "no filter"
// rather than a one-element slice containing "".
func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// queryTagList collects a repeatable, optionally comma-separated tag param.
//
// Both encodings are in live use and only one of them used to work: echo binds a
// `query:"tags_any"` string field from the FIRST occurrence only, so a client sending
// ?tags_any=a&tags_any=b (which is what the MCP REST client emits — it calls
// params.Add per tag) silently lost every value after the first. A two-tag OR filter
// quietly became a one-tag filter, which is a wrong answer rather than an error.
// Reading every occurrence and splitting each on commas accepts both spellings.
func queryTagList(c echo.Context, name string) []string {
	var out []string
	for _, raw := range c.QueryParams()[name] {
		out = append(out, splitCSV(raw)...)
	}
	return out
}

// recallGraphQuery represents query params for GET /memories/recall_graph.
type recallGraphQuery struct {
	Q               string `query:"query"`
	WorkspaceID     string `query:"workspace_id"`
	ProjectID       string `query:"project_id"`
	Hops            string `query:"hops"`             // default 2, max 5
	WeightThreshold string `query:"weight_threshold"` // default 0.3
	TaskID          string `query:"task_id"`          // optional; used as cache key discriminator
	Scope           string `query:"scope"`            // optional; restricts seeds AND expanded neighbours
	Tags            string `query:"tags"`             // comma-separated, AND filter
	TagsAny         string `query:"tags_any"`         // comma-separated, OR filter
}

// RecallGraph handles GET /api/v1/memories/recall_graph
// Multi-hop knowledge-graph traversal: seeds from hybrid recall, then BFS-expands
// along memory_edges. Returns ranked results with composite scores and provenance.
func (h *MemoryHandler) RecallGraph(c echo.Context) error {
	var q recallGraphQuery
	if err := c.Bind(&q); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid query parameters"))
	}

	if q.Q == "" {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
			"query": "query is required",
		}))
	}

	wsID, err := h.requireWorkspaceID(c, q.WorkspaceID)
	if err != nil {
		return handleError(c, err)
	}

	opts := domain.RecallGraphOpts{
		Query:           q.Q,
		WorkspaceID:     wsID,
		Hops:            2,
		WeightThreshold: 0.3,
		Scope:           q.Scope,
		Tags:            splitCSV(q.Tags),
		TagsAny:         splitCSV(q.TagsAny),
	}

	if q.ProjectID != "" {
		pid, parseErr := uuid.Parse(q.ProjectID)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid project_id"))
		}
		opts.ProjectID = &pid
	}
	if q.Hops != "" {
		if h2, parseErr := strconv.Atoi(q.Hops); parseErr == nil && h2 > 0 {
			opts.Hops = h2
		}
	}
	if q.WeightThreshold != "" {
		if wt, parseErr := strconv.ParseFloat(q.WeightThreshold, 64); parseErr == nil && wt > 0 {
			opts.WeightThreshold = wt
		}
	}
	if q.TaskID != "" {
		tid, parseErr := uuid.Parse(q.TaskID)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid task_id"))
		}
		opts.TaskID = &tid
	}

	results, err := h.memoryService.RecallGraph(c.Request().Context(), opts)
	if err != nil {
		return handleError(c, err)
	}

	if results == nil {
		results = []domain.RecallGraphResult{}
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"items": results,
		"total": len(results),
	})
}

// workspaceAllowed reports whether the authenticated caller may act on wsID.
//
// Agents are pinned to the workspace that issued their API key. Users carry no
// workspace on their token, so they are authorized against workspace_members.
//
// This is the ONLY tenant boundary in front of memories: unlike tasks/comments/
// projects, the memories table has no RLS policy, so nothing downstream will
// catch a workspace the caller was never entitled to.
func (h *MemoryHandler) workspaceAllowed(c echo.Context, wsID uuid.UUID) bool {
	if wsID == uuid.Nil {
		return false
	}

	if mw.IsAgent(c) {
		own, err := mw.GetWorkspaceID(c)
		return err == nil && own == wsID
	}

	userID, err := mw.GetUserID(c)
	if err != nil {
		return false
	}
	// GetRole errors (incl. sql.ErrNoRows) when no membership row exists.
	if _, err := h.members.GetRole(c.Request().Context(), wsID, userID); err != nil {
		return false
	}
	return true
}

// requireWorkspaceID resolves the workspace the caller is authorized to act on.
//
// A client-supplied workspace_id is NEVER trusted on its own — it is honoured
// only after the caller proves access to it. Previously raw won unconditionally,
// which let any valid agent key read and write any other workspace's memories
// via ?workspace_id= / a workspace_id body field (cross-tenant break).
func (h *MemoryHandler) requireWorkspaceID(c echo.Context, raw string) (uuid.UUID, error) {
	requested := uuid.Nil
	if raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return uuid.Nil, apierror.BadRequest("invalid workspace_id")
		}
		requested = id
	}

	// Absent an explicit workspace, fall back to the one on the auth context
	// (agent keys set this; user tokens do not).
	if requested == uuid.Nil {
		if own, err := mw.GetWorkspaceID(c); err == nil {
			requested = own
		} else {
			return uuid.Nil, apierror.BadRequest("workspace_id is required")
		}
	}

	if !h.workspaceAllowed(c, requested) {
		return uuid.Nil, apierror.Forbidden("workspace access denied")
	}
	return requested, nil
}

// SetDocumentIndexer wires the Mesh Docs recall index.
func (h *MemoryHandler) SetDocumentIndexer(x *service.DocumentIndexer) { h.docIndexer = x }

func (h *MemoryHandler) docIndexScope(c echo.Context, rawWS, rawProj string) (wsID uuid.UUID, projID *uuid.UUID, err error) {
	wsID, err = h.requireWorkspaceID(c, rawWS)
	if err != nil {
		return uuid.Nil, nil, err
	}
	if rawProj != "" {
		id, perr := uuid.Parse(rawProj)
		if perr != nil {
			return uuid.Nil, nil, apierror.BadRequest("invalid project_id")
		}
		projID = &id
	}
	return wsID, projID, nil
}

// BackfillDocIndex handles POST /api/v1/memories/backfill-doc-index
// Indexes up to `limit` (default 50) live documents that have no chunk set at
// their current version; optional project_id narrows it to one project. Call
// repeatedly until status.indexed_docs == status.live_docs. Idempotent.
// Refused while DOC_INDEX_WRITE is off.
func (h *MemoryHandler) BackfillDocIndex(c echo.Context) error {
	if h.docIndexer == nil {
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "document index not configured", "error_code": apierror.CodeServiceUnavailable})
	}
	wsID, projID, err := h.docIndexScope(c, c.QueryParam("workspace_id"), c.QueryParam("project_id"))
	if err != nil {
		return handleError(c, err)
	}
	limit := 0
	if l := c.QueryParam("limit"); l != "" {
		if n, convErr := strconv.Atoi(l); convErr == nil {
			limit = n
		}
	}
	res, err := h.docIndexer.Backfill(c.Request().Context(), wsID, projID, limit)
	if err != nil {
		return c.JSON(http.StatusConflict, map[string]string{"error": err.Error(), "error_code": apierror.CodeConflict})
	}
	return c.JSON(http.StatusOK, res)
}

// DocIndexStatus handles GET /api/v1/memories/doc-index-status.
func (h *MemoryHandler) DocIndexStatus(c echo.Context) error {
	if h.docIndexer == nil {
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "document index not configured", "error_code": apierror.CodeServiceUnavailable})
	}
	wsID, projID, err := h.docIndexScope(c, c.QueryParam("workspace_id"), c.QueryParam("project_id"))
	if err != nil {
		return handleError(c, err)
	}
	st, err := h.docIndexer.Status(c.Request().Context(), wsID, projID)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, st)
}

// docViewerFromContext says who a recall is for, so the Mesh Docs arm can show only
// what the caller could open in the project UI/API. Mirrors the project-access
// middleware: an agent sees the projects it is an explicit member of and nothing else
// (its workspace grant role deliberately does not widen this); a human sees projects
// they are a member of, or every project if they are a workspace owner/admin. No
// identity on the context yields the zero viewer, i.e. no docs.
func docViewerFromContext(c echo.Context) domain.DocViewer {
	if mw.IsAgent(c) {
		if id, err := mw.GetAgentID(c); err == nil {
			return domain.DocViewer{AgentID: &id}
		}
		return domain.DocViewer{}
	}
	id, err := mw.GetUserID(c)
	if err != nil {
		return domain.DocViewer{}
	}
	v := domain.DocViewer{UserID: &id}
	if role, ok := c.Get(mw.ContextKeyWorkspaceRole).(string); ok && (role == domain.RoleOwner || role == domain.RoleAdmin) {
		v.AllProjects = true
	}
	return v
}
