package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/arkade-os/executor/internal/core/domain/registry"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/arkade-os/executor/templates"
	"github.com/stretchr/testify/require"
)

func TestParsedResolvesArtifactsOnce(t *testing.T) {
	s, artifacts, _, tpl := newService(t)

	for range 3 {
		_, parsed, err := s.Parsed(t.Context(), tpl.ID)
		require.NoError(t, err)
		require.Equal(t, tpl.ID, parsed.ID())
	}
	require.Equal(t, 1, artifacts.gets)
}

func TestParsedReadsTheStatusFresh(t *testing.T) {
	s, _, repo, tpl := newService(t)

	stored, _, err := s.Parsed(t.Context(), tpl.ID)
	require.NoError(t, err)
	require.Equal(t, registry.TemplateStatusActive, stored.Status)

	repo.t.Status = registry.TemplateStatusDisabled
	stored, _, err = s.Parsed(t.Context(), tpl.ID)
	require.NoError(t, err)
	require.Equal(t, registry.TemplateStatusDisabled, stored.Status)
}

func TestUsableRefusesADisabledTemplate(t *testing.T) {
	s, _, repo, tpl := newService(t)

	parsed, err := s.Usable(t.Context(), tpl.ID)
	require.NoError(t, err)
	require.Equal(t, tpl.ID, parsed.ID())

	repo.t.Status = registry.TemplateStatusDisabled
	_, err = s.Usable(t.Context(), tpl.ID)
	require.ErrorIs(t, err, registry.ErrTemplateDisabled)
	_, _, err = s.Parsed(t.Context(), tpl.ID)
	require.NoError(t, err)
}

func TestRecordOutcome(t *testing.T) {
	const maxFailures = 3
	active, disabled := registry.TemplateStatusActive, registry.TemplateStatusDisabled
	fixtures := []struct {
		name         string
		status       string
		failures     int
		success      bool
		disables     bool
		wantStatus   string
		wantFailures int
	}{
		{
			name: "a failure below the maximum", status: active, failures: 1,
			wantStatus: active, wantFailures: 2,
		},
		{
			name: "a success resets the count", status: active, failures: 2, success: true,
			wantStatus: active,
		},
		{
			name: "the failure that reaches the maximum", status: active, failures: 2,
			disables: true, wantStatus: disabled, wantFailures: 3,
		},
		{
			name: "a failure above a maximum lowered since", status: active, failures: 5,
			disables: true, wantStatus: disabled, wantFailures: 6,
		},
		{
			name: "a failure of a template its failures disabled", status: disabled, failures: 3,
			wantStatus: disabled, wantFailures: 4,
		},
		{
			name:   "the maximum reached by a template disabled by hand",
			status: disabled, failures: 2, wantStatus: disabled, wantFailures: 3,
		},
		{
			name: "a success does not enable", status: disabled, failures: 3, success: true,
			wantStatus: disabled,
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			s, _, repo, tpl := newService(t)
			repo.t.Status, repo.t.Failures = f.status, f.failures
			got, err := s.RecordOutcome(t.Context(), tpl.ID, f.success, maxFailures)
			require.NoError(t, err)
			require.Equal(t, f.disables, got)
			require.Equal(t, f.wantStatus, repo.t.Status)
			require.Equal(t, f.wantFailures, repo.t.Failures)
		})
	}
}

func TestRegisterArtifactCapUnderConcurrency(t *testing.T) {
	const limit, workers = 5, 20
	repo := &artifactRows{rows: map[string]registry.Artifact{}}
	s := NewService(repo, nil, Limits{MaxArtifacts: limit})
	doc := templates.EmulatorArtifacts[slices.Sorted(maps.Keys(templates.EmulatorArtifacts))[0]]
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Go(func() {
			_, err := s.RegisterArtifact(t.Context(), distinctScript(t, doc, i))
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	var capped int
	for err := range errs {
		if err != nil {
			require.ErrorIs(t, err, registry.ErrCapReached)
			capped++
		}
	}
	require.Equal(t, workers-limit, capped)
	require.Len(t, repo.rows, limit)
}

func TestRegisterArtifactAgainAtTheCap(t *testing.T) {
	repo := &artifactRows{rows: map[string]registry.Artifact{}}
	s := NewService(repo, nil, Limits{MaxArtifacts: 1})
	doc := templates.EmulatorArtifacts[slices.Sorted(maps.Keys(templates.EmulatorArtifacts))[0]]
	first, err := s.RegisterArtifact(t.Context(), doc)
	require.NoError(t, err)
	again, err := s.RegisterArtifact(t.Context(), doc)
	require.NoError(t, err)
	require.Equal(t, first, again)
}

func TestRegisterArtifact(t *testing.T) {
	doc := templates.EmulatorArtifacts["delegated_vtxo.json"]
	fixtures := []struct {
		name       string
		stored     [][]byte
		registered [][]byte
		doc        []byte
		err        error
	}{
		{
			name:   "same contract stored before the service started",
			stored: [][]byte{doc}, doc: renamedDoc(doc, "holder"), err: registry.ErrArtifactExists,
		},
		{
			name:       "same contract registered through the service",
			registered: [][]byte{doc}, doc: renamedDoc(doc, "holder"),
			err: registry.ErrArtifactExists,
		},
		{name: "a different script", registered: [][]byte{doc}, doc: distinctScript(t, doc, 0)},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			repo := newArtifactRows(t, f.stored...)
			s := NewService(repo, nil, Limits{})
			for _, d := range f.registered {
				_, err := s.RegisterArtifact(t.Context(), d)
				require.NoError(t, err)
			}
			_, err := s.RegisterArtifact(t.Context(), f.doc)
			require.ErrorIs(t, err, f.err)
			if f.err != nil {
				require.Len(t, repo.rows, len(f.stored)+len(f.registered))
			}
		})
	}
}

func TestDeleteArtifact(t *testing.T) {
	doc := templates.EmulatorArtifacts["delegated_vtxo.json"]
	fixtures := []struct {
		name    string
		stored  [][]byte
		deleted []byte
		doc     []byte
		err     error
	}{
		{
			name:   "the same contract registers again",
			stored: [][]byte{doc}, deleted: doc, doc: renamedDoc(doc, "holder"),
		},
		{
			name:    "another stored copy still refuses it",
			stored:  [][]byte{renamedDoc(doc, "holder"), doc},
			deleted: renamedDoc(doc, "holder"), doc: renamedDoc(doc, "keeper"),
			err: registry.ErrArtifactExists,
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			s := NewService(newArtifactRows(t, f.stored...), nil, Limits{})
			require.NoError(t, s.RegisterDefaults(t.Context(), nil, nil))
			deleted, err := registry.NewArtifact(f.deleted, 0)
			require.NoError(t, err)
			require.NoError(t, s.DeleteArtifact(t.Context(), deleted.ID))
			_, err = s.RegisterArtifact(t.Context(), f.doc)
			require.ErrorIs(t, err, f.err)
		})
	}
}

func TestRegisterDefaults(t *testing.T) {
	doc := templates.EmulatorArtifacts["delegated_vtxo.json"]
	fixtures := []struct {
		name     string
		stored   [][]byte
		artifact []byte
		err      error
	}{
		{name: "a default", artifact: doc},
		{name: "a default whose contract is stored under other names",
			stored: [][]byte{renamedDoc(doc, "holder")}, artifact: doc},
		{name: "an invalid default", artifact: []byte("nope"), err: registry.ErrInvalidDocument},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			repo := newArtifactRows(t, f.stored...)
			s := NewService(repo, nil, Limits{})
			err := s.RegisterDefaults(t.Context(), map[string][]byte{"vtxo": f.artifact}, nil)
			require.ErrorIs(t, err, f.err)
			if f.err == nil {
				def, err := registry.NewArtifact(f.artifact, 0)
				require.NoError(t, err)
				require.Contains(t, repo.rows, def.ID)
			}
		})
	}
}

// artifactRows is the part of a registry.ArtifactRepository that RegisterArtifact uses.
type artifactRows struct {
	registry.ArtifactRepository
	mu   sync.Mutex
	rows map[string]registry.Artifact
}

func (r *artifactRows) Get(_ context.Context, id string) (*registry.Artifact, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.rows[id]
	if !ok {
		return nil, registry.ErrArtifactNotFound
	}
	return &a, nil
}

func (r *artifactRows) Add(_ context.Context, a *registry.Artifact) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	a.CreatedAt = time.Unix(int64(len(r.rows)), 0)
	r.rows[a.ID] = *a
	return nil
}

func (r *artifactRows) Count(context.Context) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return int64(len(r.rows)), nil
}

func (r *artifactRows) List(context.Context) ([]registry.Artifact, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.SortedFunc(maps.Values(r.rows), func(a, b registry.Artifact) int {
		return b.CreatedAt.Compare(a.CreatedAt)
	}), nil
}

func (r *artifactRows) Delete(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rows, id)
	return nil
}

type countingArtifacts struct {
	registry.ArtifactRepository
	docs map[string]registry.Artifact
	gets int
}

func (r *countingArtifacts) Get(_ context.Context, id string) (*registry.Artifact, error) {
	r.gets++
	v := r.docs[id]
	return &v, nil
}

type storedTemplate struct {
	registry.TemplateRepository
	t registry.Template
}

func (r *storedTemplate) Get(context.Context, string) (*registry.Template, error) {
	t := r.t
	return &t, nil
}

func (r *storedTemplate) AddOrUpdate(_ context.Context, t *registry.Template) error {
	r.t = *t
	return nil
}

func TestRegisterTemplateEnforcesSizeLimit(t *testing.T) {
	doc := templates.EmulatorTemplates["renew.json"]
	s := NewService(nil, nil, Limits{MaxDocumentBytes: len(doc) - 1})
	_, err := s.RegisterTemplate(t.Context(), doc)
	require.ErrorIs(t, err, registry.ErrInvalidDocument)
	require.ErrorContains(t, err, "exceeds")
}

func newService(t *testing.T) (*Service, *countingArtifacts, *storedTemplate, registry.Template) {
	t.Helper()
	artifacts := &countingArtifacts{docs: map[string]registry.Artifact{}}
	docs := map[string][]byte{}
	for _, doc := range templates.EmulatorArtifacts {
		a, err := registry.NewArtifact(doc, 0)
		require.NoError(t, err)
		artifacts.docs[a.ID] = *a
		docs[a.ID] = a.Document
	}
	decoded, err := template.Decode(templates.EmulatorTemplates["renew.json"])
	require.NoError(t, err)
	tpl, err := registry.NewDecodedTemplate(decoded, docs)
	require.NoError(t, err)
	repo := &storedTemplate{t: *tpl}
	return NewService(artifacts, repo, Limits{}), artifacts, repo, *tpl
}

func distinctScript(t *testing.T, doc []byte, i int) []byte {
	t.Helper()
	var a map[string]any
	require.NoError(t, json.Unmarshal(doc, &a))
	leaf := a["functions"].([]any)[0].(map[string]any)["leaves"].([]any)[0].(map[string]any)
	leaf["asm"] = append(leaf["asm"].([]any), fmt.Sprint(i+1), "OP_DROP")
	out, err := json.Marshal(a)
	require.NoError(t, err)
	return out
}

func newArtifactRows(t *testing.T, docs ...[]byte) *artifactRows {
	t.Helper()
	repo := &artifactRows{rows: map[string]registry.Artifact{}}
	for _, doc := range docs {
		a, err := registry.NewArtifact(doc, 0)
		require.NoError(t, err)
		require.NoError(t, repo.Add(t.Context(), a))
	}
	return repo
}

func renamedDoc(doc []byte, owner string) []byte {
	return bytes.ReplaceAll(doc, []byte("owner"), []byte(owner))
}
