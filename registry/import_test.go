package registry_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/metap-org/metap/pkg/metadata"

	_ "github.com/metap-org/tenant-manager/lifecycle"
	_ "github.com/metap-org/tenant-manager/registry"
	_ "github.com/metap-org/tenant-manager/resolve"
)

// A product imports these packages. Whatever they registered would become a table and an API in it.
func TestAProductGetsNoEntityFromTheTenantPackages(t *testing.T) {
	reg := metadata.NewMetadataRegistry()
	require.NoError(t, reg.RegisterAllSubmitted())
	require.Empty(t, reg.Definitions())
}
