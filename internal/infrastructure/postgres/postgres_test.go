package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpen(t *testing.T) {
	_, err := Open(
		t.Context(), "postgres://nobody@127.0.0.1:1/none?sslmode=disable&connect_timeout=1",
	)
	require.Error(t, err)
}
