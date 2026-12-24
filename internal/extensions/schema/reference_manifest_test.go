package schema_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestManifestV1_ConsumerManifests(t *testing.T) {
	sch := compileSchema(t)
	root := filepath.Join("..", "..", "..")
	for _, consumer := range []struct {
		name string
		path string
	}{
		{"reference extension", "examples/external-extension/mesh-extension.json"},
		{"builtin extensions", "internal/extensions/*/mesh-extension.json"},
		{"themes", "packages/mesh-theme-*/mesh-extension.json"},
	} {
		t.Run(consumer.name, func(t *testing.T) {
			files, err := filepath.Glob(filepath.Join(root, consumer.path))
			require.NoError(t, err)
			require.NotEmpty(t, files, "no manifests match %s", consumer.path)
			for _, file := range files {
				t.Run(filepath.Base(filepath.Dir(file)), func(t *testing.T) {
					require.NoError(t, validate(t, sch, file), file)
				})
			}
		})
	}
}
