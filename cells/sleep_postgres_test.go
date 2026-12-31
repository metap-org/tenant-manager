//go:build integration

package cells_test

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	dbmigrate "github.com/metap-org/metap/pkg/db/migrate"
	"github.com/metap-org/metap/pkg/tenancy"

	"github.com/metap-org/tenant-manager/cells"
	"github.com/metap-org/tenant-manager/dsn"
	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/provision"
	"github.com/metap-org/tenant-manager/registry"
)

// files is a storage in memory.
type files struct {
	mu   sync.Mutex
	kept map[string][]byte
}

func (f *files) Get(_ context.Context, id uuid.UUID, key string) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.kept[id.String()+key]
	return data, ok, nil
}

func (f *files) Put(_ context.Context, id uuid.UUID, key string, data []byte, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kept[id.String()+key] = data
	return nil
}

func (f *files) Delete(_ context.Context, id uuid.UUID, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.kept, id.String()+key)
	return nil
}

func (f *files) Open(
	ctx context.Context,
	id uuid.UUID,
	key string,
) (io.ReadCloser, int64, bool, error) {
	data, ok, _ := f.Get(ctx, id, key)
	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), ok, nil
}

func (f *files) PutStream(
	ctx context.Context,
	id uuid.UUID,
	key string,
	body io.Reader,
	kind string,
) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	return f.Put(ctx, id, key, data, kind)
}

func newSleeper(t *testing.T) (*world, *cells.Sleeper, *files) {
	t.Helper()
	w := newWorld(t)
	platform := provision.ProductMigrations(dbmigrate.Product{})
	for i := range w.All {
		w.All[i].Migrate = func(ctx context.Context, address string) error {
			if err := platform(ctx, address); err != nil {
				return err
			}
			return some(ctx, address)
		}
	}
	storage := &files{kept: map[string][]byte{}}
	return w, &cells.Sleeper{Cells: w.Cells, Storage: storage, Idle: 30 * 24 * time.Hour}, storage
}

// old makes a tenant that nobody used for 40 days.
func (w *world) old(t *testing.T) uuid.UUID {
	t.Helper()
	id := w.add(t)
	w.set(t, `UPDATE %s SET created_at = now() - interval '40 days' WHERE id = $1`, id)
	return id
}

func (w *world) sleepOf(t *testing.T, id uuid.UUID) (state string) {
	t.Helper()
	require.NoError(t, w.Pool.QueryRow(t.Context(),
		`SELECT coalesce(sleep, '') FROM `+entities.TableName+` WHERE id = $1`, id).Scan(&state))
	return state
}

func (w *world) databases(t *testing.T) []uuid.UUID {
	t.Helper()
	ids, err := w.Existing(t.Context())
	require.NoError(t, err)
	return ids
}

func TestATenantThatNobodyUsesSleepsUntilSomebodyComes(t *testing.T) {
	w, s, storage := newSleeper(t)
	id, young, busy, waiting := w.old(t), w.add(t), w.old(t), w.old(t)
	w.in(
		t,
		dsn.DefaultCell,
		busy,
		`INSERT INTO meta_outbox_events (topic, aggregate_type, aggregate_id, payload, published_at)
		VALUES ('t', 'x', gen_random_uuid(), '{}', now())`,
	)
	w.in(
		t,
		dsn.DefaultCell,
		waiting,
		`INSERT INTO meta_outbox_events (topic, aggregate_type, aggregate_id, payload, created_at)
		VALUES ('t', 'x', gen_random_uuid(), '{}', now() - interval '35 days')`,
	)

	slept, err := s.SleepIdle(t.Context(), time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, slept)
	require.Equal(t, entities.SleepAsleep, w.sleepOf(t, id))
	require.NotContains(t, w.databases(t), id)
	for _, other := range []uuid.UUID{young, busy, waiting} {
		require.Empty(t, w.sleepOf(t, other))
		require.Contains(t, w.databases(t), other)
	}
	require.Len(t, storage.kept, 2)
	// One that could not be dropped goes the next time.
	name := provision.DatabaseName(id)
	for _, cell := range w.All {
		if cell.Name == dsn.DefaultCell {
			_, err = cell.Admin.Exec(t.Context(), `CREATE DATABASE `+name)
		}
	}
	require.NoError(t, err)
	slept, err = s.SleepIdle(t.Context(), time.Now())
	require.NoError(t, err)
	require.Zero(t, slept)
	require.NotContains(t, w.databases(t), id)
	require.Error(t, w.Move(t.Context(), id, "b", func(string) {}))

	tenants := registry.New(w.Pool)
	listed, err := tenants.List(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 3, "work in the background does not wake it")
	routing, err := tenants.Get(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, tenancy.StatusAsleep, routing.Status)

	// The product asks as soon as somebody comes, and several may.
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	measures := prometheus.NewRegistry()
	s.Measures = cells.NewSleeperMeasures(measures)
	go func() { ended <- s.Run(ctx) }()
	// It listens again after it lost the database.
	listens := func() (pid int) {
		_ = w.Pool.QueryRow(
			t.Context(),
			`SELECT pid FROM pg_stat_activity WHERE datname = current_database() AND query LIKE 'LISTEN %'`,
		).Scan(&pid)
		return pid
	}
	require.Eventually(t, func() bool { return listens() > 0 }, 10*time.Second, 50*time.Millisecond)
	first := listens()
	_, err = w.Pool.Exec(t.Context(), `SELECT pg_terminate_backend($1)`, first)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		pid := listens()
		return pid > 0 && pid != first
	}, 30*time.Second, 50*time.Millisecond)
	router := tenancy.NewRouterForRegistry(nil, tenants, w.store)
	var all sync.WaitGroup
	for range 5 {
		all.Go(func() {
			var note string
			pool, err := router.PoolFor(t.Context(), id)
			if err == nil {
				err = pool.QueryRow(t.Context(), `SELECT note FROM pod.orders`).Scan(&note)
			}
			if err != nil || note != "first" {
				t.Error(note, err)
			}
		})
	}
	all.Wait()
	require.Eventually(t, func() bool {
		families, err := measures.Gather()
		if err != nil {
			return false
		}
		for _, f := range families {
			if f.GetName() == "tenant_manager_wake_duration_seconds" {
				return f.GetMetric()[0].GetHistogram().GetSampleCount() == 1
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "five asked, and it woke up once")
	stop()
	require.ErrorIs(t, <-ended, context.Canceled)
	require.Empty(t, w.sleepOf(t, id))
	w.in(t, dsn.DefaultCell, id, `INSERT INTO pod.orders (note) VALUES ('second')`)
	require.Eventually(t, func() bool {
		storage.mu.Lock()
		defer storage.mu.Unlock()
		return len(storage.kept) == 0
	}, 5*time.Second, 10*time.Millisecond)

	slept, err = s.SleepIdle(t.Context(), time.Now())
	require.NoError(t, err)
	require.Zero(t, slept, "somebody was here")
}

func TestATenantIsOpenedWhenItsSleepDidNotEnd(t *testing.T) {
	w, s, _ := newSleeper(t)
	id := w.old(t)
	w.set(t, `UPDATE %s SET sleep = 'closing' WHERE id = $1`, id)
	_, err := w.All[1].Admin.Exec(t.Context(),
		`ALTER DATABASE `+provision.DatabaseName(id)+` SET default_transaction_read_only = on`)
	require.NoError(t, err)
	require.NoError(t, s.WakeUp(t.Context(), id))
	require.Empty(t, w.sleepOf(t, id))
	w.in(t, dsn.DefaultCell, id, `INSERT INTO pod.orders (note) VALUES ('second')`)
}

func TestAWrongCopyWakesNobody(t *testing.T) {
	w, s, storage := newSleeper(t)
	id := w.old(t)
	_, err := s.SleepIdle(t.Context(), time.Now())
	require.NoError(t, err)
	key := id.String() + "sleep/database.sha256"
	right := storage.kept[key]
	storage.kept[key] = []byte("0000")
	require.ErrorContains(t, s.WakeUp(t.Context(), id), "changed")
	require.Equal(t, entities.SleepWaking, w.sleepOf(t, id))

	storage.kept[key] = right
	require.NoError(t, s.WakeUp(t.Context(), id), "it can run again")
	require.Empty(t, w.sleepOf(t, id))
}
