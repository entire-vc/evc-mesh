package domain

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestRuntimeGeminiAPIProfileValueAndEnvOrDefault(t *testing.T) {
	t.Run("defaults when env unset or whitespace", func(t *testing.T) {
		t.Setenv("MESH_RUNTIME_GEMINI_API_PROFILE", "   ")
		assert.Equal(t, RuntimeGeminiAPIProfile, RuntimeGeminiAPIProfileValue())
		assert.Equal(t, "fallback", envOrDefault("MESH_RUNTIME_GEMINI_API_PROFILE", "fallback"))
	})

	t.Run("honors trimmed env override", func(t *testing.T) {
		t.Setenv("MESH_RUNTIME_GEMINI_API_PROFILE", " custom/gemini/api ")
		assert.Equal(t, "custom/gemini/api", RuntimeGeminiAPIProfileValue())
		assert.Equal(t, "custom/gemini/api", envOrDefault("MESH_RUNTIME_GEMINI_API_PROFILE", "fallback"))
	})

	t.Run("RuntimeStageQuery validates against active profile", func(t *testing.T) {
		t.Setenv("MESH_RUNTIME_GEMINI_API_PROFILE", "custom/gemini/api")
		q := RuntimeStageQuery{
			Lane:            "worker-a",
			AgentID:         uuid.New(),
			TaskID:          uuid.New(),
			ProfileID:       "custom/gemini/api",
			Fence:           RuntimeStageFence{RuntimeStageCatalog: RuntimeStageCatalog{CatalogRevision: 1, CatalogDigest: strings.Repeat("a", 64)}, AdmissionRevision: 1},
			ProfileRevision: RuntimeProfileRevision(1),
			PoolSetDigest:   strings.Repeat("b", 64),
		}
		assert.True(t, q.Valid())
		q.ProfileID = "google/gemini/api"
		assert.False(t, q.Valid())
	})
}
