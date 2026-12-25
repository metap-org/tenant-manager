//go:build integration

package cells_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/metap-org/metap/pkg/audit"
	dbmigrate "github.com/metap-org/metap/pkg/db/migrate"

	"github.com/metap-org/tenant-manager/dsn"
	"github.com/metap-org/tenant-manager/provision"
)

type shelf map[string][]byte

func (s shelf) Put(_ context.Context, _ uuid.UUID, key string, data []byte, _ string) error {
	s[key] = data
	return nil
}

func (s shelf) Get(_ context.Context, _ uuid.UUID, key string) ([]byte, bool, error) {
	data, ok := s[key]
	return data, ok, nil
}

func (s shelf) Exists(_ context.Context, _ uuid.UUID, key string) (bool, error) {
	_, ok := s[key]
	return ok, nil
}

func (s shelf) Delete(context.Context, uuid.UUID, string) error { return nil }

func TestOldHistoryLeavesOnceTheProductHasIt(t *testing.T) {
	ctx, w := t.Context(), newWorld(t)
	for i := range w.All {
		w.All[i].Migrate = provision.ProductMigrations(dbmigrate.Product{})
	}
	now := time.Now().UTC()
	old := now.AddDate(0, -5, 0)
	tenant := func(cell string) (uuid.UUID, *pgxpool.Pool) {
		id := uuid.New()
		w.set(
			t,
			`INSERT INTO %s (id, name, state, cell) VALUES ($1, gen_random_uuid()::text, 'provisioning', '`+cell+`')`,
			id,
		)
		_, err := w.Provision(ctx, id)
		require.NoError(t, err)
		w.set(t, `UPDATE %s SET state = 'active' WHERE id = $1`, id)
		address, err := w.store.For(dsn.Ref(cell, provision.DatabaseName(id)))
		require.NoError(t, err)
		pool, err := pgxpool.New(ctx, address)
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		_, err = pool.Exec(ctx, `SELECT meta_ensure_audit_partitions($1, 0)`, old)
		require.NoError(t, err)
		require.NoError(t, audit.NewPostgresStore(pool).Record(ctx, id,
			audit.Entry{TenantID: id, Entity: "pod.orders", RecordID: id, OccurredAt: old}))
		return id, pool
	}
	entries := func(pool *pgxpool.Pool) (n int) {
		require.NoError(
			t,
			pool.QueryRow(ctx, `SELECT count(*) FROM meta_audit_trail_entries`).Scan(&n),
		)
		return n
	}
	id, stored := tenant("b")
	_, missing := tenant(dsn.DefaultCell)
	written, err := audit.Archive(ctx, stored, shelf{}, id, now)
	require.NoError(t, err)
	require.Equal(t, 1, written)
	// The next month has no table, as after a long time without a release.
	next := audit.MonthsAgo(now, -1)
	_, err = missing.Exec(ctx, `DROP TABLE meta_audit_trail_entries_`+next.Format("200601"))
	require.NoError(t, err)

	removed, err := w.KeepHistory(ctx, 0, now)
	require.NoError(t, err)
	require.Zero(t, removed)
	var there bool
	require.NoError(t, missing.QueryRow(
		ctx,
		`SELECT to_regclass('meta_audit_trail_entries_`+next.Format(
			"200601",
		)+`') IS NOT NULL`,
	).Scan(&there))
	require.True(t, there)

	// One without its database does not stop the others.
	broken := uuid.New()
	w.set(t, `INSERT INTO %s (id, name, state, cell) VALUES ($1, 'broken', 'active', 'b')`, broken)
	removed, err = w.KeepHistory(ctx, 3, now)
	require.ErrorContains(t, err, broken.String())
	require.Positive(t, removed)
	require.Zero(t, entries(stored))
	require.Equal(t, 1, entries(missing), "nobody has stored it")
}
