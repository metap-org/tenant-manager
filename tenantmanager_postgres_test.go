//go:build integration

package tenantmanager_test

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbmigrate "github.com/metap-org/metap/pkg/db/migrate"
	"github.com/metap-org/metap/pkg/tenancy"
	"github.com/metap-org/metap/pkg/testkit"

	"github.com/metap-org/tenant-manager/dsn"
	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/migrations"
	"github.com/metap-org/tenant-manager/provision"
	"github.com/metap-org/tenant-manager/registry"
)

// world is tenant-manager's own database plus a server on which tenant databases are created.
type world struct {
	pool        *pgxpool.Pool // tenant-manager's database
	provisioner *provision.Provisioner
	store       *dsn.Store
	router      *tenancy.Router
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := context.Background()
	pool := testkit.NewPostgres(t)
	_, err := dbmigrate.Product{
		Name: "tenant-manager",
		FS:   migrations.FS,
	}.Up(ctx, pool)
	require.NoError(t, err)

	base, err := url.Parse(testkit.NewDatabaseURL(t))
	require.NoError(t, err)
	base.Path = "/PLACEHOLDER"
	store, err := dsn.NewStore(strings.Replace(base.String(), "PLACEHOLDER", "{database}", 1), nil)
	require.NoError(t, err)
	admin, err := pgxpool.New(ctx, testkit.NewDatabaseURL(t))
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	p := &provision.Provisioner{
		Admin:   admin,
		DSN:     store.For,
		Migrate: provision.ProductMigrations(dbmigrate.Product{}),
	}
	router := tenancy.NewRouter(pool, tenancy.NewRegistryCache(registry.New(pool)), store)
	return &world{
		pool:        pool,
		provisioner: p,
		store:       store,
		router:      router,
	}
}

func (w *world) addTenant(t *testing.T, state string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := w.pool.Exec(context.Background(),
		fmt.Sprintf(`INSERT INTO %s (id, name, state) VALUES ($1, $2, $3)`, entities.TableName),
		id, "t-"+id.String(), state)
	require.NoError(t, err)
	return id
}

func currentDatabase(t *testing.T, w *world, id uuid.UUID) string {
	t.Helper()
	tx, err := w.router.Begin(context.Background(), id)
	require.NoError(t, err)
	defer tx.Rollback(context.Background())
	var name string
	require.NoError(t, tx.QueryRow(context.Background(), `SELECT current_database()`).Scan(&name))
	return name
}

func TestEachTenantIsServedFromItsOwnDatabase(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	a, b := w.addTenant(t, entities.StateActive), w.addTenant(t, entities.StateActive)
	for _, id := range []uuid.UUID{a, b} {
		name, err := w.provisioner.Provision(ctx, id)
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.provisioner.Drop(context.Background(), id) })
		assert.Equal(t, provision.DatabaseName(id), name)
	}
	assert.Equal(t, provision.DatabaseName(a), currentDatabase(t, w, a))
	assert.Equal(t, provision.DatabaseName(b), currentDatabase(t, w, b))

	// The new database got metap's platform tables.
	pool, err := w.router.PoolFor(ctx, a)
	require.NoError(t, err)
	var has bool
	require.NoError(
		t,
		pool.QueryRow(ctx, `SELECT to_regclass('meta_users') IS NOT NULL`).Scan(&has),
	)
	assert.True(t, has)
}

func TestProvisioningTwiceCreatesNothingNew(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	id := w.addTenant(t, entities.StateProvisioning)
	t.Cleanup(func() { _ = w.provisioner.Drop(context.Background(), id) })
	_, err := w.provisioner.Provision(ctx, id)
	require.NoError(t, err)
	_, err = w.provisioner.Provision(ctx, id)
	require.NoError(t, err, "a half-finished provision can be run again")
}

func TestTenantsThatExistGetTheMigrationsOfANewRelease(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	a, b := w.addTenant(t, entities.StateActive), w.addTenant(t, entities.StateSuspended)
	for _, id := range []uuid.UUID{a, b} {
		t.Cleanup(func() { _ = w.provisioner.Drop(context.Background(), id) })
		_, err := w.provisioner.Provision(ctx, id)
		require.NoError(t, err)
	}
	gone := w.addTenant(t, entities.StateActive)

	w.provisioner.Migrate = provision.ProductMigrations(dbmigrate.Product{
		Name: "shop",
		FS:   fstest.MapFS{"0001_things.up.sql": {Data: []byte("CREATE TABLE things (id int)")}},
	})
	results := map[uuid.UUID]error{}
	err := w.provisioner.UpgradeAll(ctx, []uuid.UUID{gone, a, b}, 2, func(id uuid.UUID, err error) {
		results[id] = err
	})
	require.ErrorContains(
		t,
		err,
		provision.DatabaseName(gone),
		"one failure does not stop the others",
	)
	require.Len(t, results, 3)
	for _, id := range []uuid.UUID{a, b} {
		require.NoError(t, results[id])
		url, err := w.store.For(provision.DatabaseName(id))
		require.NoError(t, err)
		pool, err := pgxpool.New(ctx, url)
		require.NoError(t, err)
		var has bool
		require.NoError(
			t,
			pool.QueryRow(ctx, `SELECT to_regclass('things') IS NOT NULL`).Scan(&has),
		)
		pool.Close()
		assert.True(t, has)
	}
	existing, err := w.provisioner.Existing(ctx)
	require.NoError(t, err)
	assert.NotContains(t, existing, gone, "a missing database does not come back empty")
}

func TestATenantThatIsNotActiveOrIsUnknownIsRefused(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	for state, want := range map[string]error{
		entities.StateSuspended:    nil,
		entities.StateProvisioning: nil,
		entities.StateDeleted:      nil,
	} {
		_ = want
		id := w.addTenant(t, state)
		_, err := w.router.Begin(ctx, id)
		assert.Error(t, err, "state %s must not be served", state)
	}
	_, err := w.router.Begin(ctx, uuid.New())
	assert.Error(t, err, "an unknown tenant must not fall back to the shared database")
}

func TestTheRegistryAnswersWithTheTenantsOwnDatabase(t *testing.T) {
	w := newWorld(t)
	id := w.addTenant(t, entities.StateActive)
	r, err := registry.New(w.pool).Get(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, tenancy.StatusActive, r.Status)
	assert.Equal(t, provision.DatabaseName(id), r.Strategy.DsnSecretRef)
	assert.Equal(t, tenancy.StrategyDedicatedDb, r.Strategy.Kind)
}

func TestTheRegistryListsOnlyTenantsThatHaveADatabaseToVisit(t *testing.T) {
	w := newWorld(t)
	active := w.addTenant(t, entities.StateActive)
	suspended := w.addTenant(t, entities.StateSuspended)
	w.addTenant(t, entities.StateProvisioning)
	w.addTenant(t, entities.StateDeleted)

	list, err := registry.New(w.pool).List(context.Background())
	require.NoError(t, err)
	got := map[uuid.UUID]tenancy.TenantStatus{}
	for _, s := range list {
		got[s.ID] = s.Status
		assert.Equal(t, tenancy.StrategyDedicatedDb, s.Strategy.Kind)
		assert.Equal(t, provision.DatabaseName(s.ID), s.Strategy.DsnSecretRef)
		assert.False(t, s.CreatedAt.IsZero())
	}
	assert.Equal(
		t,
		map[uuid.UUID]tenancy.TenantStatus{
			active:    tenancy.StatusActive,
			suspended: tenancy.StatusSuspended,
		},
		got,
	)
}

func TestATenantHasLimitsOfItsOwn(t *testing.T) {
	w := newWorld(t)
	id := w.addTenant(t, entities.StateActive)
	tenants := registry.New(w.pool)
	number := func(n int64) *int64 { return &n }
	limits, err := tenants.Limits(t.Context(), id)
	require.NoError(t, err)
	assert.Empty(t, limits)

	_, err = tenants.SetLimits(t.Context(), id, map[string]*int64{"stores": number(100), "pictureGB": number(0)})
	require.NoError(t, err)
	after, err := tenants.SetLimits(t.Context(), id, map[string]*int64{"stores": nil, "requestsPerSecond": number(9)})
	require.NoError(t, err)
	limits, err = tenants.Limits(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{"pictureGB": 0, "requestsPerSecond": 9}, limits)
	assert.Equal(t, limits, after)

	for name, change := range map[string]map[string]*int64{
		"a negative number": {"stores": number(-1)},
		"a strange name":    {"stores; drop": number(1)},
	} {
		_, err = tenants.SetLimits(t.Context(), id, change)
		require.Error(t, err, name)
	}
	_, err = tenants.SetLimits(t.Context(), uuid.New(), map[string]*int64{"stores": number(1)})
	require.ErrorIs(t, err, registry.ErrNoTenant)
	gone := w.addTenant(t, entities.StateDeleted)
	_, err = tenants.SetLimits(t.Context(), gone, map[string]*int64{"stores": number(1)})
	require.ErrorIs(t, err, registry.ErrNoTenant)
}
