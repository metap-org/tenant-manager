//go:build integration

package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/metap-org/metap/pkg/app"
	"github.com/metap-org/metap/pkg/auth/jwks"
	dbmigrate "github.com/metap-org/metap/pkg/db/migrate"
	"github.com/metap-org/metap/pkg/testkit"

	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/lifecycle"
	"github.com/metap-org/tenant-manager/migrations"
	"github.com/metap-org/tenant-manager/registry"
)

const lifecycleSecret = "boot-test-secret"

// bootTenantManager runs the real binary wiring (options()) against a migrated database and
// returns its base URL and tenant-manager's own database. It exists because /lifecycle is mounted in
// Routes, which no other test reaches: a wiring mistake there would only show on a deployed process.
func bootTenantManager(t *testing.T, secret string) (string, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	dbURL := testkit.NewDatabaseURL(t)
	pool, err := pgxpool.New(ctx, dbURL)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = dbmigrate.Product{
		Name: "tenant-manager",
		FS:   migrations.FS,
	}.Up(ctx, pool)
	require.NoError(t, err)

	keys := t.TempDir()
	_, err = jwks.GenerateKeyFile(keys, "k1")
	require.NoError(t, err)

	base, err := url.Parse(testkit.NewDatabaseURL(t))
	require.NoError(t, err)
	base.Path = "/PLACEHOLDER"

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())

	t.Setenv("DATABASE_URL", dbURL)
	t.Setenv("RABBITMQ_URL", "amqp://guest:guest@127.0.0.1:1")
	t.Setenv("JWKS_KEYS_DIR", keys)
	t.Setenv("TENANT_ADMIN_DATABASE_URL", testkit.NewDatabaseURL(t))
	t.Setenv("TENANT_DSN_TEMPLATE", strings.Replace(base.String(), "PLACEHOLDER", "{database}", 1))
	t.Setenv("LIFECYCLE_SECRET", secret)
	t.Setenv("TENANT_PURGE_INTERVAL_SECONDS", "0")
	t.Setenv("COOKIE_SECURE", "false")
	t.Setenv("DEFAULT_TENANT_ID", uuid.NewString())
	t.Setenv("HOST", "127.0.0.1")
	t.Setenv("PORT", fmt.Sprint(port))

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx, options()) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
	})

	addr := fmt.Sprintf("http://127.0.0.1:%d", port)
	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			require.NoError(t, err, "the service stopped while booting")
		default:
		}
		resp, err := http.Get(addr + "/health")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 30*time.Second, 100*time.Millisecond, "the service never became healthy")
	return addr, pool
}

func call(t *testing.T, method, url, bearer, body string) int {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(t, err)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	return resp.StatusCode
}

func TestTheBootedServiceServesLifecycleOnlyToTheSharedSecret(t *testing.T) {
	addr, pool := bootTenantManager(t, lifecycleSecret)
	id := uuid.New()
	_, err := pool.Exec(
		context.Background(),
		fmt.Sprintf(
			`INSERT INTO %s (id, name, state) VALUES ($1, 'acme', $2)`,
			entities.TableName,
		),
		id,
		entities.StateActive,
	)
	require.NoError(t, err)

	one := addr + "/lifecycle/tenants/" + id.String()
	assert.Equal(
		t,
		http.StatusOK,
		call(t, http.MethodGet, one, lifecycleSecret, ""),
		"the shared secret reaches the handler",
	)
	assert.Equal(
		t,
		http.StatusUnauthorized,
		call(t, http.MethodGet, one, "", ""),
		"no credential is refused",
	)
	assert.Equal(
		t,
		http.StatusUnauthorized,
		call(t, http.MethodGet, one, "not-the-secret", ""),
		"a wrong secret is refused",
	)

	// A deletion goes through the mounted route to tenant-manager's own table.
	assert.Equal(t, http.StatusNoContent,
		call(t, http.MethodPost, one+"/deletion", lifecycleSecret, `{"retentionSeconds":3600}`))
	assert.Equal(
		t,
		http.StatusNoContent,
		call(t, http.MethodPost, one+"/deletion/cancel", lifecycleSecret, ""),
	)
}

func TestTheBootedServiceServesNoLifecycleWithoutASecret(t *testing.T) {
	addr, _ := bootTenantManager(t, "")
	one := addr + "/lifecycle/tenants/" + uuid.NewString()
	// Not mounted at all: even the secret a client might guess reaches nothing.
	assert.Equal(
		t,
		http.StatusNotFound,
		call(t, http.MethodGet, one, lifecycleSecret, ""),
		"an empty LIFECYCLE_SECRET serves nothing",
	)
	assert.Equal(t, http.StatusNotFound, call(t, http.MethodGet, one, "", ""))
}

func TestLimitTenant(t *testing.T) {
	_, pool := bootTenantManager(t, "")
	id := uuid.New()
	_, err := pool.Exec(t.Context(),
		`INSERT INTO tm.tm_tenants (id, name, state) VALUES ($1, 'acme', 'active')`, id)
	require.NoError(t, err)
	run := func(args ...string) (string, error) {
		var out strings.Builder
		err := limitTenant(t.Context(), registry.New(pool), append([]string{id.String()}, args...), &out)
		return out.String(), err
	}
	for _, step := range []struct{ arg, says string }{
		{"stores=100", "stores=100\n"},
		{"requestsPerSecond=20", "requestsPerSecond=20\nstores=100\n"},
		{"stores=", "requestsPerSecond=20\n"},
		{"requestsPerSecond=", "no limits of its own\n"},
	} {
		says, err := run(step.arg)
		require.NoError(t, err)
		assert.Equal(t, step.says, says)
		says, err = run()
		require.NoError(t, err)
		assert.Equal(t, step.says, says)
	}
	for _, wrong := range []string{"stores", "stores=many", "stores=-1", "=1"} {
		_, err := run(wrong)
		require.Error(t, err, wrong)
	}
}

func TestIndexMembersOfASuspendedWorkspace(t *testing.T) {
	_, pool := bootTenantManager(t, "")
	all, store, err := openCells(t.Context(), pool)
	require.NoError(t, err)
	t.Cleanup(all.Close)
	for _, state := range []string{"active", "suspended", "deleted"} {
		id := uuid.New()
		_, err := pool.Exec(t.Context(), `INSERT INTO tm.tm_tenants (id, name, state) VALUES ($1, $2, $2)`, id, state)
		require.NoError(t, err)
		name, err := all.Provision(t.Context(), id)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, all.Drop(context.Background(), id)) })
		own, err := pgxpool.New(t.Context(), strings.Replace(os.Getenv("TENANT_DSN_TEMPLATE"), "{database}", name, 1))
		require.NoError(t, err)
		_, err = own.Exec(t.Context(), `INSERT INTO meta_users (id, email, password_hash)
			VALUES ($1, 'ann@example.com', 'x')`, uuid.New())
		own.Close()
		require.NoError(t, err)
	}
	var out strings.Builder
	require.NoError(t, indexMembers(t.Context(), pool, store, &out))
	assert.Equal(t, "2 indexed, 0 failed\n", out.String())
	service := &lifecycle.Service{Pool: pool}
	seen := func() (names []string) {
		all, err := service.WorkspacesOf(t.Context(), "ann@example.com")
		require.NoError(t, err)
		for _, one := range all {
			names = append(names, one.Name)
		}
		return names
	}
	assert.Equal(t, []string{"active"}, seen())
	_, err = pool.Exec(t.Context(), `UPDATE tm.tm_tenants SET state = 'active' WHERE state = 'suspended'`)
	require.NoError(t, err)
	assert.Equal(t, []string{"active", "suspended"}, seen())
}
