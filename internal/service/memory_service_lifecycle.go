package service

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// ListMemories returns a richly-filtered, paginated list of memories using the repository
// List method. Unlike Recall, this path does not perform hybrid search — it delegates all
// filtering and ordering to the database.
func (s *memoryService) ListMemories(ctx context.Context, filter domain.MemoryListFilter) (*RecallResult, error) {
	if filter.Limit <= 0 {
		filter.Limit = 20
	}
	if filter.Limit > 100 {
		filter.Limit = 100
	}

	result, err := s.memRepo.List(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("memory list: %w", err)
	}

	return &RecallResult{
		Items:        result.Items,
		Total:        result.Total,
		Limit:        filter.Limit,
		Offset:       filter.Offset,
		DecayApplied: result.DecayApplied,
	}, nil
}

// GetProjectKnowledge returns memories for a workspace/project pair with optional pagination.
// When projectID is nil (workspace-tier), filter.Limit/Offset/MinImportance/TagsAny are applied.
// Returns the slice and total count before pagination.
func (s *memoryService) GetProjectKnowledge(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID, filter domain.MemoryListFilter) ([]domain.Memory, int64, error) {
	return s.memRepo.ListByWorkspaceProject(ctx, workspaceID, projectID, filter)
}

// SetProjectKnowledge upserts a project-scoped knowledge entry by key.
// Category is stored as a "category:{value}" tag. Returns the upserted memory and outcome.
func (s *memoryService) SetProjectKnowledge(ctx context.Context, input SetProjectKnowledgeInput) (*domain.Memory, string, error) {
	if input.Key == "" {
		return nil, "", apierror.ValidationError(map[string]string{
			"key": "key is required",
		})
	}
	if len(input.Key) > 80 {
		return nil, "", apierror.ValidationError(map[string]string{
			"key": fmt.Sprintf("key must be 80 bytes or fewer (got %d bytes / %d characters)", len(input.Key), utf8.RuneCountInString(input.Key)),
		})
	}
	if !keySlugRegex.MatchString(input.Key) {
		return nil, "", apierror.ValidationError(map[string]string{
			"key": "key must match pattern ^[a-z0-9][a-z0-9-]*[a-z0-9]$ (lowercase alphanumeric with hyphens)",
		})
	}
	if input.Value == "" {
		return nil, "", apierror.ValidationError(map[string]string{
			"value": "value is required",
		})
	}
	if len(input.Value) > 4000 {
		return nil, "", apierror.ValidationError(map[string]string{
			"value": fmt.Sprintf("value must be 4000 bytes or fewer (got %d bytes / %d characters)", len(input.Value), utf8.RuneCountInString(input.Value)),
		})
	}

	// Build tags: caller-supplied + optional category tag.
	tags := make([]string, 0, len(input.Tags)+1)
	tags = append(tags, input.Tags...)
	if input.Category != "" {
		tags = append(tags, "category:"+input.Category)
	}

	sourceType := domain.MemorySourceType(input.SourceType)
	if sourceType == "" {
		sourceType = domain.SourceAgent
	}

	projID := &input.ProjectID
	mem := &domain.Memory{
		WorkspaceID: input.WorkspaceID,
		ProjectID:   projID,
		AgentID:     input.AgentID,
		Key:         input.Key,
		Content:     input.Value,
		Scope:       domain.ScopeProject,
		Tags:        tags,
		SourceType:  sourceType,
		SourceURL:   input.SourceURL,
		Relevance:   1.0,
	}

	remResult, err := s.Remember(ctx, mem, domain.MemoryWriteIntent{
		Reason: "project knowledge upsert",
	})
	if err != nil {
		return nil, "", fmt.Errorf("set_project_knowledge: %w", err)
	}
	outcome := remResult.Outcome

	// ── Amendment 4: canonical-supersede ─────────────────────────────────────────
	// Every set_project_knowledge call writes a canonical (project-scoped) fact.
	// If memories exist in the same project that share ≥60% semantic tag overlap
	// with the new canonical entry, they are likely stale predecessors. Create a
	// supersedes edge from the canonical entry → stale memory and archive the stale
	// one so it drops off the recall top. Only memories with importance_score < 0.75
	// are superseded: canonical/decision entries (≥0.75) are never auto-archived.
	if s.edgeRepo != nil && mem.ID != uuid.Nil {
		semanticTags := filterSemanticTags(mem.Tags)
		if len(semanticTags) > 0 {
			if candidates, scanErr := s.memRepo.FindByScope(ctx, mem.WorkspaceID, mem.ProjectID, string(mem.Scope), 200); scanErr == nil {
				for _, candidate := range candidates {
					if candidate.ID == mem.ID || candidate.Archived {
						continue
					}
					if candidate.ImportanceScore >= 0.75 {
						continue
					}
					candidateSemantic := filterSemanticTags([]string(candidate.Tags))
					if len(candidateSemantic) == 0 {
						continue
					}
					if tagOverlapRatio(candidateSemantic, semanticTags) >= 0.6 {
						edge := &domain.MemoryEdge{
							MemoryFromID:     mem.ID,
							MemoryToID:       candidate.ID,
							RelationshipType: domain.EdgeSupersedes,
							Weight:           1.0,
							WorkspaceID:      mem.WorkspaceID,
						}
						_ = s.edgeRepo.UpsertEdge(ctx, edge)
						_ = s.memRepo.SetArchived(ctx, candidate.ID, true)
					}
				}
			}
		}
	}

	return mem, outcome, nil
}

// Forget deletes a memory by ID. Agents may only delete their own agent-scope memories.
// Admins (isAdmin=true) may delete any memory.
func (s *memoryService) Forget(ctx context.Context, id uuid.UUID, actorAgentID *uuid.UUID, isAdmin bool, reason string) error {
	mem, err := s.memRepo.GetByID(ctx, id)
	if err != nil {
		return fmt.Errorf("memory forget: get by id: %w", err)
	}
	if mem == nil {
		return apierror.NotFound("Memory")
	}

	if !isAdmin {
		// Non-admin agents may only delete memories they created (matching agent_id).
		if actorAgentID == nil {
			return apierror.Forbidden("only admins can delete memories created by other actors")
		}
		if mem.AgentID == nil || *mem.AgentID != *actorAgentID {
			return apierror.Forbidden("agents may only delete their own memories")
		}
	}

	if requireMemoryReason() && strings.TrimSpace(reason) == "" {
		return apierror.ValidationError(map[string]string{
			"reason": "reason is required: say why this memory should stop being recalled; memory was not deleted",
		})
	}

	// Record what is being removed BEFORE removing it. Order matters: if the
	// delete succeeded and the snapshot then failed, the content would be gone
	// with no record of what it had been — the one outcome this is here to
	// prevent. Written this way round, a failure to record aborts the delete
	// and the caller still has the memory.
	if err := s.memRepo.AppendRevision(ctx, domain.MemoryRevision{
		MemoryID:     mem.ID,
		Version:      mem.Version + 1,
		Content:      mem.Content,
		Tags:         mem.Tags,
		Action:       domain.MemoryActionForgotten,
		Reason:       trimmedOrNil(reason),
		ActorAgentID: actorAgentID,
		// Captured from the still-live row, one step before it stops existing —
		// this is what lets the Revisions endpoint authorize this exact row
		// after the delete below removes the memory it would otherwise check.
		WorkspaceID: &mem.WorkspaceID,
	}); err != nil {
		return fmt.Errorf("memory forget: record revision: %w", err)
	}

	if err := s.memRepo.Delete(ctx, id); err != nil {
		return fmt.Errorf("memory forget: delete: %w", err)
	}
	return nil
}

// ListRevisions returns the recorded history of one memory, newest first.
func (s *memoryService) ListRevisions(ctx context.Context, memoryID uuid.UUID, limit int) ([]domain.MemoryRevision, error) {
	mem, err := s.memRepo.GetByID(ctx, memoryID)
	if err != nil {
		return nil, fmt.Errorf("memory revisions: get by id: %w", err)
	}
	if mem == nil {
		return nil, apierror.NotFound("Memory")
	}
	revs, err := s.memRepo.ListRevisions(ctx, memoryID, limit)
	if err != nil {
		return nil, fmt.Errorf("memory revisions: list: %w", err)
	}
	return revs, nil
}

// GetByID returns a single memory by primary key.
func (s *memoryService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Memory, error) {
	mem, err := s.memRepo.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("memory get by id: %w", err)
	}
	if mem == nil {
		return nil, apierror.NotFound("Memory")
	}
	return mem, nil
}

// memoryExportItem is the YAML representation of a single memory for export/import.
type memoryExportItem struct {
	Key        string   `yaml:"key"`
	Content    string   `yaml:"content"`
	Scope      string   `yaml:"scope"`
	ProjectID  string   `yaml:"project_id,omitempty"`
	Tags       []string `yaml:"tags,omitempty"`
	SourceType string   `yaml:"source_type"`
}

// memoryExportDoc is the top-level YAML document structure.
type memoryExportDoc struct {
	Version  string             `yaml:"version"`
	Memories []memoryExportItem `yaml:"memories"`
}

// ExportMemories serialises all non-expired memories for the workspace (optionally
// filtered to a single project) as a YAML document.
func (s *memoryService) ExportMemories(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]byte, error) {
	// Limit=0 → no pagination: export always fetches all matching records.
	memories, _, err := s.memRepo.ListByWorkspaceProject(ctx, workspaceID, projectID, domain.MemoryListFilter{})
	if err != nil {
		return nil, fmt.Errorf("memory export: list: %w", err)
	}

	doc := memoryExportDoc{
		Version:  "1",
		Memories: make([]memoryExportItem, 0, len(memories)),
	}
	for _, m := range memories {
		item := memoryExportItem{
			Key:        m.Key,
			Content:    m.Content,
			Scope:      string(m.Scope),
			SourceType: string(m.SourceType),
			Tags:       m.Tags,
		}
		if m.ProjectID != nil {
			item.ProjectID = m.ProjectID.String()
		}
		doc.Memories = append(doc.Memories, item)
	}

	data, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("memory export: marshal yaml: %w", err)
	}
	return data, nil
}
