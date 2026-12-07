package provision

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/metap-org/tenant-manager/dsn"
)

func TestADatabaseIsNamedFromTheTenantIdAlone(t *testing.T) {
	id := uuid.MustParse("01234567-89ab-cdef-0123-456789abcdef")
	assert.Equal(t, "tenant_0123456789abcdef0123456789abcdef", DatabaseName(id))
	assert.True(
		t,
		dsn.ValidDatabaseName(DatabaseName(id)),
		"what is created is what the store will resolve",
	)
	assert.NotEqual(t, DatabaseName(id), DatabaseName(uuid.New()))
}
