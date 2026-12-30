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
	byID := artifactsByID(t, Artifacts)
	for name, doc := range Templates {
		t.Run(name, func(t *testing.T) {
			_, err := template.Parse(doc, byID)
			require.NoError(t, err)
		})
	}
}

func TestRegisteredExcludesOnchainHTLCV2(t *testing.T) {
	artifacts, docs := Registered()
	_, embeddedArtifact := artifacts["unified-htlc-v2.json"]
	_, embeddedTemplate := docs["htlc_onchain_v2.json"]
	require.False(t, embeddedArtifact)
	require.False(t, embeddedTemplate)
}

func TestCompiler02Templates(t *testing.T) {
	fixtures := []struct{ name, id string }{
		{"renew.json", "c5ddd38b46ed6291f7936a75bb8e228dfaceda4e0929d4af3d71b8bf9470ac6d"},
		{"board.json", "da76a9155c5e29919b83d099062d176bf416e3c2449148ca8b13c09268f30fe2"},
		{"htlc.json", "6cfd3cfb725903edc3621a72783edff76ed5c14cf4a16ebef068d9f15c278258"},
		{"htlc_onchain.json", "d968cfdd04fd19572669ba502e4b597953cbcbb5c0790cf1077a32fc13708101"},
		{"collab_exit.json", "1f3e30eab4c51ebe51ec8c2160b0fca03db35a596b7488f751e3d4f07ef13522"},
	}
	require.Len(t, Compiler02Templates, len(fixtures))
	byID := artifactsByID(t, Compiler02Artifacts)
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			tmpl, err := template.Parse(Compiler02Templates[f.name], byID)
			require.NoError(t, err)
			require.Equal(t, f.id, tmpl.ID(), "wallets delegate under this id")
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

func artifactsByID(t *testing.T, docs map[string][]byte) map[string][]byte {
	t.Helper()
	byID := map[string][]byte{}
	for _, doc := range docs {
		a, err := artifact.Parse(doc)
		require.NoError(t, err)
		byID[a.ID()] = doc
	}
	return byID
}
