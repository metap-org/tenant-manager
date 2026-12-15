//go:build integration

package resolve_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbmigrate "github.com/metap-org/metap/pkg/db/migrate"
	"github.com/metap-org/metap/pkg/testkit"

	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/migrations"
	"github.com/metap-org/tenant-manager/resolve"
)

func TestTheMiddlewareNamesTheTenantOfASignInFromTheHost(t *testing.T) {
	pool := testkit.NewPostgres(t)
	ctx := context.Background()
	_, err := dbmigrate.Product{Name: "tenant-manager", FS: migrations.FS}.Up(ctx, pool)
	require.NoError(t, err)
	id := uuid.New()
	_, err = pool.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (id, name, state, hostname) VALUES ($1, 'Acme', $2, 'acme.example.com')`,
		entities.TableName), id, entities.StateActive)
	require.NoError(t, err)

	var seen string
	h := resolve.Middleware(resolve.New(pool))(http.HandlerFunc(
		func(_ http.ResponseWriter, r *http.Request) { seen = r.Header.Get(resolve.HeaderTenantID) },
	))
	call := func(host, path, header string) string {
		seen = ""
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Host = host
		if header != "" {
			req.Header.Set(resolve.HeaderTenantID, header)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
		return seen
	}

	assert.Equal(
		t,
		id.String(),
		call("acme.example.com", "/auth/login", ""),
		"host names the tenant",
	)
	assert.Equal(
		t,
		id.String(),
		call("ACME.example.com:443", "/auth/login/passkey", ""),
		"any login path, host normalised",
	)
	assert.Empty(t, call("acme.example.com", "/api/zones", ""), "other paths are not looked up")
	assert.Empty(
		t,
		call("unknown.example.com", "/auth/login", ""),
		"an unknown host passes through unnamed",
	)
	other := uuid.NewString()
	assert.Equal(
		t,
		other,
		call("acme.example.com", "/auth/login", other),
		"a header the caller sent is kept",
	)
}
