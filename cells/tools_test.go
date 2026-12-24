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
