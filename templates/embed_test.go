package templates

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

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
