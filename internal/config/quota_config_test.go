package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaConfig_Defaults(t *testing.T) {
	keys := []string{
		"MESH_ALLOW_WORKSPACE_CREATE",
		"MESH_ALLOW_WORKSPACE_DELETE",
		"MESH_MAX_OWNED_WORKSPACES_PER_USER",
		"MESH_DEFAULT_MAX_USERS_PER_WORKSPACE",
		"MESH_DEFAULT_MAX_AGENTS_PER_WORKSPACE",
		"MESH_DEFAULT_MAX_PROJECTS_PER_WORKSPACE",
		"MESH_DEFAULT_MAX_TOTAL_PROJECTS_PER_WORKSPACE",
		"MESH_DEFAULT_MAX_STORAGE_BYTES",
		"MESH_DEFAULT_MAX_TASKS_PER_WORKSPACE",
		"MESH_DEFAULT_MAX_DOCS_PER_WORKSPACE",
		"MESH_DEFAULT_MAX_MEMORIES_PER_WORKSPACE",
		"MESH_QUOTA_UPGRADE_URL",
		"MESH_ADMIN_API_TOKEN",
	}
	for _, k := range keys {
		t.Setenv(k, "")
	}

	cfg := Load()
	assert.True(t, cfg.Quota.AllowWorkspaceCreate)
	assert.True(t, cfg.Quota.AllowWorkspaceDelete)
	assert.Equal(t, 0, cfg.Quota.MaxOwnedWorkspacesPerUser)
	assert.Equal(t, 0, cfg.Quota.DefaultMaxUsersPerWorkspace)
	assert.Equal(t, 0, cfg.Quota.DefaultMaxAgentsPerWorkspace)
	assert.Equal(t, 0, cfg.Quota.DefaultMaxProjectsPerWorkspace)
	assert.Equal(t, 0, cfg.Quota.DefaultMaxTotalProjectsPerWorkspace)
	assert.Equal(t, int64(0), cfg.Quota.DefaultMaxStorageBytes)
	assert.Equal(t, 0, cfg.Quota.DefaultMaxTasksPerWorkspace)
	assert.Equal(t, 0, cfg.Quota.DefaultMaxDocsPerWorkspace)
	assert.Equal(t, 0, cfg.Quota.DefaultMaxMemoriesPerWorkspace)
	assert.Equal(t, "", cfg.Quota.UpgradeURL)
	assert.Equal(t, "", cfg.Quota.AdminAPIToken)
	require.NoError(t, cfg.Validate())
}

func TestQuotaConfig_ValidateRejectsNegativeLimits(t *testing.T) {
	cases := []struct {
		name string
		env  string
	}{
		{"owned", "MESH_MAX_OWNED_WORKSPACES_PER_USER"},
		{"users", "MESH_DEFAULT_MAX_USERS_PER_WORKSPACE"},
		{"agents", "MESH_DEFAULT_MAX_AGENTS_PER_WORKSPACE"},
		{"projects", "MESH_DEFAULT_MAX_PROJECTS_PER_WORKSPACE"},
		{"total_projects", "MESH_DEFAULT_MAX_TOTAL_PROJECTS_PER_WORKSPACE"},
		{"storage", "MESH_DEFAULT_MAX_STORAGE_BYTES"},
		{"tasks", "MESH_DEFAULT_MAX_TASKS_PER_WORKSPACE"},
		{"docs", "MESH_DEFAULT_MAX_DOCS_PER_WORKSPACE"},
		{"memories", "MESH_DEFAULT_MAX_MEMORIES_PER_WORKSPACE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.env, "-1")
			cfg := Load()
			err := cfg.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.env)
		})
	}
}

func TestQuotaConfig_LoadsValues(t *testing.T) {
	t.Setenv("MESH_ALLOW_WORKSPACE_CREATE", "false")
	t.Setenv("MESH_ALLOW_WORKSPACE_DELETE", "false")
	t.Setenv("MESH_MAX_OWNED_WORKSPACES_PER_USER", "2")
	t.Setenv("MESH_DEFAULT_MAX_USERS_PER_WORKSPACE", "5")
	t.Setenv("MESH_DEFAULT_MAX_AGENTS_PER_WORKSPACE", "10")
	t.Setenv("MESH_DEFAULT_MAX_PROJECTS_PER_WORKSPACE", "20")
	t.Setenv("MESH_DEFAULT_MAX_TOTAL_PROJECTS_PER_WORKSPACE", "50")
	t.Setenv("MESH_DEFAULT_MAX_STORAGE_BYTES", "1048576")
	t.Setenv("MESH_DEFAULT_MAX_TASKS_PER_WORKSPACE", "500")
	t.Setenv("MESH_DEFAULT_MAX_DOCS_PER_WORKSPACE", "200")
	t.Setenv("MESH_DEFAULT_MAX_MEMORIES_PER_WORKSPACE", "1000")
	t.Setenv("MESH_QUOTA_UPGRADE_URL", " https://billing.example.com/upgrade ")
	t.Setenv("MESH_ADMIN_API_TOKEN", " test-token ")

	cfg := Load()
	assert.False(t, cfg.Quota.AllowWorkspaceCreate)
	assert.False(t, cfg.Quota.AllowWorkspaceDelete)
	assert.Equal(t, 2, cfg.Quota.MaxOwnedWorkspacesPerUser)
	assert.Equal(t, 5, cfg.Quota.DefaultMaxUsersPerWorkspace)
	assert.Equal(t, 10, cfg.Quota.DefaultMaxAgentsPerWorkspace)
	assert.Equal(t, 20, cfg.Quota.DefaultMaxProjectsPerWorkspace)
	assert.Equal(t, 50, cfg.Quota.DefaultMaxTotalProjectsPerWorkspace)
	assert.Equal(t, int64(1048576), cfg.Quota.DefaultMaxStorageBytes)
	assert.Equal(t, 500, cfg.Quota.DefaultMaxTasksPerWorkspace)
	assert.Equal(t, 200, cfg.Quota.DefaultMaxDocsPerWorkspace)
	assert.Equal(t, 1000, cfg.Quota.DefaultMaxMemoriesPerWorkspace)
	assert.Equal(t, "https://billing.example.com/upgrade", cfg.Quota.UpgradeURL)
	assert.Equal(t, "test-token", cfg.Quota.AdminAPIToken)
	require.NoError(t, cfg.Validate())
}
