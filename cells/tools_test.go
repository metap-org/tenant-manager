package cells

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestToolsOfPostgresGetNoPassword(t *testing.T) {
	address, password, err := forTools(
		"postgres://app:s%20cret@db:5432/tenant_x?pool_max_conns=4&sslmode=disable",
	)
	require.NoError(t, err)
	require.Equal(t, "postgres://app@db:5432/tenant_x?sslmode=disable", address)
	require.Equal(t, "s cret", password)
	_, _, err = forTools("host=db password=secret")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "secret")
}

func TestVersionOfATool(t *testing.T) {
	for said, want := range map[string]int{
		"pg_dump (PostgreSQL) 16.16 (Ubuntu 16.16-0ubuntu0.24.04.1)\n": 16,
		"pg_restore (PostgreSQL) 18beta1\n":                            18,
	} {
		got, err := majorOf(said)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	_, err := majorOf("something else")
	require.Error(t, err)
}
