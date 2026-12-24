//go:build integration

package cells_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/metap-org/tenant-manager/cells"
	"github.com/metap-org/tenant-manager/dsn"
	"github.com/metap-org/tenant-manager/registry"
)

// queues gives each cell a database of the product with a queue like that of metap.
func (w *world) queues(t *testing.T) {
	t.Helper()
	w.JobsDatabase = "jobs_" + uuid.NewString()[:8]
	for i := range w.All {
		admin := w.All[i].Admin
		_, err := admin.Exec(t.Context(), `CREATE DATABASE `+w.JobsDatabase)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := admin.Exec(
				context.Background(),
				`DROP DATABASE `+w.JobsDatabase+` WITH (FORCE)`,
			)
			require.NoError(t, err)
		})
		w.queue(t, w.All[i], `CREATE TABLE meta_queue_jobs (
			id uuid PRIMARY KEY, tenant_id uuid NOT NULL, kind varchar(120) NOT NULL, payload jsonb NOT NULL,
			status varchar(20) NOT NULL DEFAULT 'queued', attempts int NOT NULL DEFAULT 0,
			available_at timestamptz NOT NULL DEFAULT now(), lease_token uuid, last_error text,
			created_at timestamptz NOT NULL DEFAULT now(), started_at timestamptz, finished_at timestamptz)`)
	}
}

func (w *world) queue(t *testing.T, cell cells.Cell, sql string, args ...any) []string {
	t.Helper()
	config := cell.Admin.Config().ConnConfig.Copy()
	config.Database = w.JobsDatabase
	conn, err := pgx.ConnectConfig(t.Context(), config)
	require.NoError(t, err)
	defer conn.Close(context.Background()) //nolint:errcheck
	rows, err := conn.Query(t.Context(), sql, args...)
	require.NoError(t, err)
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return got
}

func TestJobsMoveWithTheirTenant(t *testing.T) {
	w := newWorld(t)
	id, other := w.add(t), w.add(t)
	w.queues(t)
	b, home := w.All[0], w.All[1]
	later := time.Now().Add(time.Hour)
	w.queue(t, home, `
		INSERT INTO meta_queue_jobs (id, tenant_id, kind, payload, status, attempts, available_at) VALUES
			(gen_random_uuid(), $1, 'later', '{"a": [1]}', 'queued', 2, $3),
			(gen_random_uuid(), $1, 'busy', '{}', 'running', 1, $3),
			(gen_random_uuid(), $1, 'over', '{}', 'done', 1, now()),
			(gen_random_uuid(), $2, 'of another', '{}', 'queued', 0, now())`, id, other, later)
	// One was there already, from a move that broke off.
	w.queue(
		t,
		b,
		`INSERT INTO meta_queue_jobs (id, tenant_id, kind, payload) VALUES ($1, $2, 'twice', '{}')`,
		id,
		id,
	)
	w.queue(
		t,
		home,
		`INSERT INTO meta_queue_jobs (id, tenant_id, kind, payload) VALUES ($1, $2, 'twice', '{}')`,
		id,
		id,
	)

	require.NoError(t, w.Move(t.Context(), id, "b", quiet))
	require.Equal(
		t,
		[]string{"of another", "over"},
		w.queue(t, home, `SELECT kind FROM meta_queue_jobs ORDER BY kind`),
	)
	require.Equal(
		t,
		[]string{
			"busy queued 1 false {}",
			`later queued 2 true {"a": [1]}`,
			"twice queued 0 false {}",
		},
		w.queue(t, b, `SELECT concat_ws(' ', kind, status, attempts,
			CASE WHEN available_at > now() + interval '1 minute' THEN 'true' ELSE 'false' END, payload)
			FROM meta_queue_jobs ORDER BY kind`),
	)

	require.NoError(t, w.Move(t.Context(), id, dsn.DefaultCell, quiet), "and back")
	require.Empty(t, w.queue(t, b, `SELECT kind FROM meta_queue_jobs`))
}

func TestAProcessOfOneCell(t *testing.T) {
	w := newWorld(t)
	here, there := w.add(t), w.add(t)
	require.NoError(t, w.Move(t.Context(), there, "b", quiet))
	all := registry.New(w.Pool)
	require.False(t, all.Partial())
	for cell, mine := range map[string]uuid.UUID{dsn.DefaultCell: here, "b": there} {
		part := all.InCell(cell)
		require.True(t, part.Partial())
		listed, err := part.List(t.Context())
		require.NoError(t, err)
		require.Len(t, listed, 1)
		require.Equal(t, mine, listed[0].ID)
		for _, id := range []uuid.UUID{here, there} {
			_, err := part.Get(t.Context(), id)
			if id == mine {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, registry.ErrElsewhere)
			}
		}
		got, err := part.Get(t.Context(), uuid.New())
		require.NoError(t, err)
		require.Equal(
			t,
			"deleted",
			got.Status.String(),
			"nobody knows it, so it is not in another cell",
		)
		found, err := part.Cell(t.Context(), mine)
		require.NoError(t, err)
		require.Equal(t, cell, found)
	}
	listed, err := all.List(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 2)
	found, err := all.Cell(t.Context(), uuid.New())
	require.NoError(t, err)
	require.Empty(t, found)
}
