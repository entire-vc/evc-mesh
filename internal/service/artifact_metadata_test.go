package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMergeArtifactMetadataNull(t *testing.T) {
	// An upload can carry valid JSON null; async TR enrichment must not panic.
	got := mergeMetadata(json.RawMessage(`null`), "tr_published", true)
	require.JSONEq(t, `{"tr_published":true}`, string(got))
}
