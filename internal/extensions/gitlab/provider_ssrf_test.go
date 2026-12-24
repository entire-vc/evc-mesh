package gitlab_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/extensions"
)

func TestValidate_BaseURLSSRFChecks(t *testing.T) {
	p := prov(nil, nil)
	require.NoError(t, p.Validate(extensions.LevelInstance, map[string]any{"base_url": "https://gitlab.example.com", "token": "tok"}))
	require.Error(t, p.Validate(extensions.LevelInstance, map[string]any{"base_url": "   "}))
	for _, bad := range []string{
		"   ",
		"\n",
		"file:///etc/passwd",
		"ftp://gitlab.example.com",
		"https://user:pass@gitlab.example.com",
		"https://@gitlab.example.com",
		"https://gitlab.example.com\n",
		"not a url",
	} {
		require.Error(t, p.Validate(extensions.LevelInstance, map[string]any{"base_url": bad, "token": "tok"}), bad)
	}
}
