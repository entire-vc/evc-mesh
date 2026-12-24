package config

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRunnerCatalogSyncAgentConfig(t *testing.T) {
	const key = "MESH_RUNNER_CATALOG_SYNC_AGENT_ID"
	id := uuid.New()
	t.Setenv(key, "")
	cfg := Load()
	require.NoError(t, cfg.Validate())
	require.Equal(t, uuid.Nil, cfg.Spark.RunnerCatalogSyncAgentID)

	t.Setenv(key, id.String())
	cfg = Load()
	require.NoError(t, cfg.Validate())
	require.Equal(t, id, cfg.Spark.RunnerCatalogSyncAgentID)

	t.Setenv(key, id.String()+","+uuid.NewString())
	cfg = Load()
	require.ErrorContains(t, cfg.Validate(), key)
	require.Equal(t, uuid.Nil, cfg.Spark.RunnerCatalogSyncAgentID)
}
