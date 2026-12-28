package domain

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// DefaultAssigneeType determines who new tasks are assigned to by default.
type DefaultAssigneeType string

const (
	DefaultAssigneeUser  DefaultAssigneeType = "user"
	DefaultAssigneeAgent DefaultAssigneeType = "agent"
	DefaultAssigneeNone  DefaultAssigneeType = "none"
)

// ProjectRoleAdmin, ProjectRoleMember, ProjectRoleViewer are the valid project-level roles.
const (
	ProjectRoleAdmin  = "admin"
	ProjectRoleMember = "member"
	ProjectRoleViewer = "viewer"
)

// ProjectMember represents a user's or agent's explicit membership in a project with a specific role.
// Exactly one of UserID or AgentID must be set (enforced by DB CHECK constraint).
type ProjectMember struct {
	ID        uuid.UUID  `json:"id" db:"id"`
	ProjectID uuid.UUID  `json:"project_id" db:"project_id"`
	UserID    *uuid.UUID `json:"user_id,omitempty" db:"user_id"`
	AgentID   *uuid.UUID `json:"agent_id,omitempty" db:"agent_id"`
	Role      string     `json:"role" db:"role"`
	CreatedAt time.Time  `json:"created_at" db:"created_at"`
	UpdatedAt time.Time  `json:"updated_at" db:"updated_at"`
}

// IsUserMember returns true if this membership belongs to a user.
func (m *ProjectMember) IsUserMember() bool {
	return m.UserID != nil && *m.UserID != uuid.Nil
}

// IsAgentMember returns true if this membership belongs to an agent.
func (m *ProjectMember) IsAgentMember() bool {
	return m.AgentID != nil && *m.AgentID != uuid.Nil
}

// ProjectMemberWithUser embeds ProjectMember with the associated user's brief info.
type ProjectMemberWithUser struct {
	ProjectMember
	User             *UserBrief `json:"user,omitempty"`
	AgentName        string     `json:"agent_name,omitempty"`
	AgentRole        string     `json:"agent_role,omitempty"`
	AgentDescription string     `json:"agent_description,omitempty"`
}

// DodGateConfig defines a single named Definition-of-Done gate for a project.
// Gates are stored in Project.Settings under the "dod_gates" key.
type DodGateConfig struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
}

// ProjectSettings is the typed view of the Project.Settings JSONB blob.
type ProjectSettings struct {
	AllowUngatedUserAssignee bool            `json:"allow_ungated_user_assignee,omitempty"`
	DodGates                 []DodGateConfig `json:"dod_gates,omitempty"`
	// RejectBlocksOnMonitor turns the add_dependency warning for a `blocks`
	// edge on a monitor/umbrella/recurring blocker into a 409. Off by default.
	RejectBlocksOnMonitor bool `json:"reject_blocks_on_monitor,omitempty"`
}

// Project belongs to a Workspace and contains tasks, statuses, and custom fields.
type Project struct {
	ID                  uuid.UUID           `json:"id" db:"id"`
	WorkspaceID         uuid.UUID           `json:"workspace_id" db:"workspace_id"`
	Name                string              `json:"name" db:"name"`
	Description         string              `json:"description" db:"description"`
	Slug                string              `json:"slug" db:"slug"`
	Icon                string              `json:"icon" db:"icon"`
	Settings            json.RawMessage     `json:"settings" db:"settings"`
	DefaultAssigneeType DefaultAssigneeType `json:"default_assignee_type" db:"default_assignee_type"`
	IsArchived          bool                `json:"is_archived" db:"is_archived"`
	CreatedAt           time.Time           `json:"created_at" db:"created_at"`
	UpdatedAt           time.Time           `json:"updated_at" db:"updated_at"`

	// URL is the canonical deep-link, e.g. https://mesh.example.invalid/p/<id>.
	// The full /w/<wsSlug>/p/<slug> path needs the workspace slug, which the
	// project row doesn't know — /p/<id> is resolved client-side by
	// web/src/pages/project-deep-link.tsx, the same trade-off Task.URL and
	// Document.URL already make. Computed per-response by the handler, never
	// stored, hence db:"-" and omitempty (the zero value never serializes).
	URL string `json:"url,omitempty" db:"-"`
}

// GetSettings parses the Project.Settings JSONB into a typed ProjectSettings struct.
// Returns an empty struct (not an error) if settings are absent or malformed.
func (p *Project) GetSettings() ProjectSettings {
	if len(p.Settings) == 0 {
		return ProjectSettings{}
	}
	var s ProjectSettings
	_ = json.Unmarshal(p.Settings, &s)
	return s
}
