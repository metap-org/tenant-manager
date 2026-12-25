//go:build integration

package provision_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/metap-org/metap/pkg/testkit"

	"github.com/metap-org/tenant-manager/provision"
)

// The owner of a database may not end a session of a superuser, and autovacuum is one.
func TestADatabaseGoesAlsoWhenASuperuserWorksInIt(t *testing.T) {
	super := testkit.NewPostgres(t)
	exec := func(sql string) {
		_, err := super.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	exec(`DROP DATABASE IF EXISTS drop_test`)
	exec(`DROP ROLE IF EXISTS drop_tester`)
	exec(`CREATE ROLE drop_tester LOGIN CREATEDB PASSWORD 'drop_tester'`)
	t.Cleanup(func() { _, _ = super.Exec(t.Context(), `DROP ROLE drop_tester`) })
	exec(`CREATE DATABASE drop_test OWNER drop_tester`)

	as := func(user, database string) *pgxpool.Pool {
		config := super.Config()
		config.ConnConfig.Database = database
		if user != "" {
			config.ConnConfig.User, config.ConnConfig.Password = user, user
		}
		pool, err := pgxpool.NewWithConfig(t.Context(), config)
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		require.NoError(t, pool.Ping(t.Context()))
		return pool
	}
	inside, owner := as("", "drop_test"), as("drop_tester", "postgres")
	as("drop_tester", "drop_test")

	time.AfterFunc(time.Second, inside.Close)
	require.NoError(t, provision.DropDatabase(t.Context(), owner, "drop_test"))
	var there bool
	require.NoError(t, super.QueryRow(t.Context(),
		`SELECT EXISTS (SELECT FROM pg_database WHERE datname = 'drop_test')`).Scan(&there))
	require.False(t, there)
}
