package templates

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arkade-os/executor/pkg/template"
	"github.com/arkade-os/executor/pkg/template/artifact"
	"github.com/stretchr/testify/require"
)

func TestTemplates(t *testing.T) {
	byID := map[string][]byte{}
	for _, doc := range Artifacts {
		a, err := artifact.Parse(doc)
		require.NoError(t, err)
		byID[a.ID()] = doc
	}
	for name, doc := range Templates {
		t.Run(name, func(t *testing.T) {
			_, err := template.Parse(doc, byID)
			require.NoError(t, err)
		})
	}
}

func TestArtifacts(t *testing.T) {
	sources, err := filepath.Glob("artifacts/*.ark")
	require.NoError(t, err)
	require.NotEmpty(t, sources)
	for _, path := range sources {
		t.Run(filepath.Base(path), func(t *testing.T) {
			source, err := os.ReadFile(path)
			require.NoError(t, err)
			var compiled struct {
				Source struct {
					Entry string
					Files map[string]string
				}
			}
			name := strings.TrimSuffix(filepath.Base(path), ".ark") + ".json"
			require.NoError(t, json.Unmarshal(Artifacts[name], &compiled))
			require.Equal(
				t, string(source), compiled.Source.Files[compiled.Source.Entry],
				"compiled from another source: run make artifacts",
			)
		})
	}
}
