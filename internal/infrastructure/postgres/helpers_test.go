package postgres

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/domain/registry"
	"github.com/stretchr/testify/require"
)

func testDB(t *testing.T) *DB {
	t.Helper()
	dsn := testDSN()
	raw, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), "DROP SCHEMA public CASCADE; CREATE SCHEMA public")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	db, err := Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func testDSN() string {
	if dsn := os.Getenv("EXECUTOR_DATABASE_URL"); dsn != "" {
		return dsn
	}
	return "postgres://postgres@localhost:5432/executor?sslmode=disable"
}

func seededDB(t *testing.T) (*DB, int64) {
	t.Helper()
	db := testDB(t)
	tpl := testTemplate("t")
	require.NoError(t, db.Templates().AddOrUpdate(t.Context(), &tpl))
	d := testDelegation("a")
	require.NoError(t, db.Delegations().AddOrUpdate(t.Context(), &d))
	return db, d.ID
}

func testTemplate(id string) registry.Template {
	return registry.Template{
		ID:          id,
		Document:    []byte("doc " + id),
		ArtifactIDs: []string{"x"},
		Params: []registry.Param{
			{Name: "owner", Type: "pubkey"},
		},
		Type:   "proof",
		Status: registry.TemplateStatusActive,
	}
}

func testDelegation(fingerprint string) delegation.Delegation {
	return delegation.Delegation{
		Fingerprint: fingerprint,
		TemplateID:  "t",
		Variables:   map[string]string{"owner": "02ab"},
		Inputs: []delegation.Input{{
			Name: "funds", Script: "5120aa", Tapscripts: []string{"51"},
			Address: "addr-" + fingerprint, Sequence: 0xffffffff,
		}},
		Status: delegation.StatusActive,
	}
}

func testSpawned(fingerprint string, streamID int64) delegation.Delegation {
	d := testDelegation(fingerprint)
	d.StreamID = streamID
	return d
}

func testStream() delegation.Stream {
	return delegation.Stream{
		TemplateID: "t",
		Variables:  map[string]string{"a": "01"},
		Status:     delegation.StatusActive,
	}
}

func testCoin(outpoint string, delegationID int64, createdAt time.Time) delegation.Coin {
	return delegation.Coin{
		Outpoint:     outpoint,
		DelegationID: delegationID,
		Input:        0,
		Script:       "5120aa",
		Amount:       1000,
		ExpiresAt:    createdAt.Add(time.Hour),
		CreatedAt:    createdAt,
		Due:          createdAt.Add(30 * time.Minute),
		Status:       delegation.Present,
	}
}

func cancelDelegation(t *testing.T, db *DB, id int64) {
	t.Helper()
	cancelled := delegation.Delegation{ID: id, Status: delegation.StatusCancelled}
	require.NoError(t, db.Delegations().AddOrUpdate(t.Context(), &cancelled))
}
