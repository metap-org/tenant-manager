//go:build integration

package cells_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	dbmigrate "github.com/metap-org/metap/pkg/db/migrate"
	"github.com/metap-org/metap/pkg/tenancy"
	"github.com/metap-org/metap/pkg/testkit"

	"github.com/metap-org/tenant-manager/cells"
	"github.com/metap-org/tenant-manager/dsn"
	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/migrations"
	"github.com/metap-org/tenant-manager/provision"
	"github.com/metap-org/tenant-manager/registry"
)

// second is a server besides the one of metap's testkit, as cells are servers.
func second(t *testing.T) string {
	t.Helper()
	address := os.Getenv("TEST_SECOND_DATABASE_URL")
	require.NotEmpty(t, address, "set TEST_SECOND_DATABASE_URL to another Postgres server")
	return address
}

type world struct {
	*cells.Cells
	store *dsn.Store
}

func template(t *testing.T, address string) string {
	t.Helper()
	base, err := url.Parse(address)
	require.NoError(t, err)
	base.Path = "/PLACEHOLDER"
	query := base.Query()
	query.Set("pool_max_conns", "3")
	base.RawQuery = query.Encode()
	return strings.Replace(base.String(), "PLACEHOLDER", "{database}", 1)
}

// some is a product with what a plain copy of rows would miss.
func some(ctx context.Context, address string) error {
	conn, err := connect(ctx, address)
	if err != nil {
		return err
	}
	defer conn.Close(ctx) //nolint:errcheck
	_, err = conn.Exec(ctx, `
		CREATE SCHEMA IF NOT EXISTS pod;
		CREATE TABLE IF NOT EXISTS pod.orders (id bigserial PRIMARY KEY, note text NOT NULL);
		CREATE TABLE IF NOT EXISTS pod.history (at date NOT NULL, order_id bigint REFERENCES pod.orders (id))
			PARTITION BY RANGE (at);
		CREATE TABLE IF NOT EXISTS pod.history_2026 PARTITION OF pod.history
			FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`)
	return err
}

func connect(ctx context.Context, address string) (*pgx.Conn, error) {
	config, err := pgxpool.ParseConfig(address)
	if err != nil {
		return nil, err
	}
	return pgx.ConnectConfig(ctx, config.ConnConfig)
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldOf(t, testkit.NewEmptyDatabaseURL(t), second(t))
}

// newWorldOf has the cells default and b on these servers, with the users in the addresses.
func newWorldOf(t *testing.T, first, other string) *world {
	t.Helper()
	ctx := t.Context()
	pool := testkit.NewPostgres(t)
	_, err := dbmigrate.Product{
		Name: "tenant-manager",
		FS:   migrations.FS,
	}.Up(ctx, pool)
	require.NoError(t, err)
	store, err := dsn.NewCellStore(map[string]string{
		dsn.DefaultCell: template(t, first),
		"b":             template(t, other),
	}, nil)
	require.NoError(t, err)
	w := &world{
		Cells: &cells.Cells{Pool: pool},
		store: store,
	}
	for name, address := range map[string]string{dsn.DefaultCell: first, "b": other} {
		admin, err := pgxpool.New(ctx, address)
		require.NoError(t, err)
		w.All = append(w.All, cells.New(name, true, admin, store, some))
	}
	if w.All[0].Name != "b" {
		w.All[0], w.All[1] = w.All[1], w.All[0]
	}
	t.Cleanup(func() {
		rows, err := pool.Query(context.Background(), `SELECT id FROM `+entities.TableName)
		require.NoError(t, err)
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err)
		for _, id := range ids {
			require.NoError(t, w.Drop(context.Background(), id))
		}
		w.Close()
	})
	return w
}

// add makes a tenant with one order in the default cell.
func (w *world) add(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	w.set(
		t,
		`INSERT INTO %s (id, name, state, cell) VALUES ($1, gen_random_uuid()::text, 'provisioning', 'default')`,
		id,
	)
	_, err := w.Provision(t.Context(), id)
	require.NoError(t, err)
	w.set(t, `UPDATE %s SET state = 'active' WHERE id = $1`, id)
	w.in(t, dsn.DefaultCell, id, `INSERT INTO pod.orders (note) VALUES ('first')`)
	w.in(t, dsn.DefaultCell, id, `INSERT INTO pod.history VALUES ('2026-12-24', 1)`)
	return id
}

func (w *world) set(t *testing.T, sql string, id uuid.UUID) {
	t.Helper()
	_, err := w.Pool.Exec(t.Context(), fmt.Sprintf(sql, entities.TableName), id)
	require.NoError(t, err)
}

// in runs SQL in the database of a tenant in a cell.
func (w *world) in(t *testing.T, cell string, id uuid.UUID, sql string) {
	t.Helper()
	require.NoError(t, w.try(t, cell, id, sql))
}

func (w *world) try(t *testing.T, cell string, id uuid.UUID, sql string) error {
	t.Helper()
	address, err := w.store.For(dsn.Ref(cell, provision.DatabaseName(id)))
	require.NoError(t, err)
	conn, err := connect(t.Context(), address)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background()) //nolint:errcheck
	_, err = conn.Exec(t.Context(), sql)
	return err
}

func (w *world) routing(t *testing.T, id uuid.UUID) *tenancy.TenantRouting {
	t.Helper()
	got, err := registry.New(w.Pool).Get(t.Context(), id)
	require.NoError(t, err)
	return got
}

func quiet(string) {}

// The service of the product knows nothing of the move here, which is the worst case. Each order that it
// got an answer for has to be in the new cell.
func TestNoOrderIsLostInAMove(t *testing.T) {
	w := newWorld(t)
	id := w.add(t)
	address, err := w.store.For(provision.DatabaseName(id))
	require.NoError(t, err)
	service, err := pgxpool.New(t.Context(), address)
	require.NoError(t, err)
	defer service.Close()
	ctx, stop := context.WithCancel(t.Context())
	type result struct{ saved, refused int }
	results := make(chan result)
	go func() {
		var got result
		for ctx.Err() == nil {
			if _, err := service.Exec(
				ctx,
				`INSERT INTO pod.orders (note) VALUES ('busy')`,
			); err != nil {
				got.refused++
				time.Sleep(time.Millisecond)
				continue
			}
			got.saved++
		}
		results <- got
	}()
	time.Sleep(200 * time.Millisecond)

	require.NoError(t, w.Move(t.Context(), id, "b", quiet))
	time.Sleep(200 * time.Millisecond)
	stop()
	got := <-results
	require.Positive(t, got.saved)
	require.Positive(t, got.refused)

	routing := w.routing(t, id)
	require.Equal(t, tenancy.StatusActive, routing.Status)
	pool, err := tenancy.NewRouterForRegistry(w.Pool, registry.New(w.Pool), w.store).
		PoolFor(t.Context(), id)
	require.NoError(t, err)
	defer pool.Close()
	var orders, history int
	require.NoError(t, pool.QueryRow(
		t.Context(),
		`SELECT (SELECT count(*) FROM pod.orders), (SELECT count(*) FROM pod.history)`,
	).Scan(&orders, &history))
	// An order whose answer was lost with the connection may be there too.
	require.InDelta(t, got.saved+1, orders, 1)
	require.GreaterOrEqual(t, orders, got.saved+1)
	require.Equal(t, 1, history)
	_, err = pool.Exec(t.Context(), `INSERT INTO pod.orders (note) VALUES ('after')`)
	require.NoError(t, err, "it takes writes, and the numbers go on")

	require.Error(t, w.try(t, dsn.DefaultCell, id, `SELECT 1`), "nobody can read the old one")
	require.NoError(t, w.Move(t.Context(), id, "b", quiet), "once more is no error")
	dropped, err := w.DropRetired(t.Context(), time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Empty(t, dropped, "not yet")
	dropped, err = w.DropRetired(t.Context(), time.Now())
	require.NoError(t, err)
	require.Contains(t, strings.Join(dropped, " "), fmt.Sprintf("moved_%x_", [16]byte(id)))

	require.NoError(t, w.Move(t.Context(), id, dsn.DefaultCell, quiet), "and back")
	w.in(t, dsn.DefaultCell, id, `INSERT INTO pod.orders (note) VALUES ('back')`)
}

func TestAMoveThatFailsChangesNothing(t *testing.T) {
	w := newWorld(t)
	id := w.add(t)
	ctx, cancel := context.WithCancel(t.Context())
	err := w.Move(ctx, id, "b", func(line string) {
		if line == "Copying." {
			cancel()
		}
	})
	require.ErrorContains(t, err, "stays in cell default")
	require.Equal(t, tenancy.StatusActive, w.routing(t, id).Status)
	w.in(t, dsn.DefaultCell, id, `INSERT INTO pod.orders (note) VALUES ('goes on')`)
	require.Error(t, w.try(t, "b", id, `SELECT 1`), "no half copy is left")
	require.Error(t, w.Cancel(t.Context(), id), "nothing to cancel")
	require.ErrorContains(t, w.Move(t.Context(), id, "c", quiet), "no cell")
	w.set(t, `UPDATE %s SET state = 'deleted' WHERE id = $1`, id)
	require.ErrorContains(t, w.Move(t.Context(), id, "b", quiet), "deleted")
}

// broken leaves a tenant as a process that died while it copied.
func (w *world) broken(t *testing.T, id uuid.UUID) {
	t.Helper()
	name := provision.DatabaseName(id)
	w.set(t, `UPDATE %s SET "movingTo" = 'b' WHERE id = $1`, id)
	_, err := w.All[1].Admin.Exec(t.Context(),
		`ALTER DATABASE `+name+` SET default_transaction_read_only = on`)
	require.NoError(t, err)
	_, err = w.All[0].Admin.Exec(t.Context(), `CREATE DATABASE `+name)
	require.NoError(t, err)
	w.in(t, "b", id, `CREATE TABLE half (id int)`)
}

func TestAfterACrash(t *testing.T) {
	w := newWorld(t)
	again, back := w.add(t), w.add(t)
	w.broken(t, again)
	w.broken(t, back)
	require.Equal(t, tenancy.StatusMigrating, w.routing(t, again).Status)
	require.ErrorContains(t, w.Move(t.Context(), again, dsn.DefaultCell, quiet), "did not end")
	require.Error(t, w.UpgradeAll(t.Context(), 1, func(string, uuid.UUID, error) {}))

	require.NoError(t, w.Move(t.Context(), again, "b", quiet))
	w.in(t, "b", again, `INSERT INTO pod.orders (note) VALUES ('new')`)
	require.Error(t, w.try(t, "b", again, `SELECT * FROM half`))

	require.NoError(t, w.Cancel(t.Context(), back))
	require.Equal(t, tenancy.StatusActive, w.routing(t, back).Status)
	w.in(t, dsn.DefaultCell, back, `INSERT INTO pod.orders (note) VALUES ('old')`)
	require.Error(t, w.try(t, "b", back, `SELECT 1`))
}

func TestToolsOfAnotherVersionAreRefusedFirst(t *testing.T) {
	w := newWorld(t)
	id := w.add(t)
	for _, version := range []string{"9", "99"} {
		tools := t.TempDir()
		for _, name := range []string{"pg_dump", "pg_restore"} {
			//nolint:gosec // It must be a program.
			require.NoError(t, os.WriteFile(filepath.Join(tools, name),
				[]byte("#!/bin/sh\necho '"+name+" (PostgreSQL) "+version+".1'\n"), 0o700))
		}
		t.Setenv("PATH", tools+string(os.PathListSeparator)+"/usr/bin:/bin")
		err := w.Move(t.Context(), id, "b", func(line string) { t.Error("it began: " + line) })
		require.ErrorContains(t, err, "pg_dump is of Postgres "+version)
	}
	require.Equal(t, tenancy.StatusActive, w.routing(t, id).Status)
}

func TestADatabaseThatNobodyExpectsStays(t *testing.T) {
	w := newWorld(t)
	id := w.add(t)
	_, err := w.All[0].Admin.Exec(t.Context(), `CREATE DATABASE `+provision.DatabaseName(id))
	require.NoError(t, err)
	w.in(t, "b", id, `CREATE TABLE precious (id int)`)
	require.ErrorContains(t, w.Move(t.Context(), id, "b", quiet), "nobody knows why")
	w.in(t, "b", id, `SELECT * FROM precious`)
	require.Equal(t, tenancy.StatusActive, w.routing(t, id).Status)
}

func TestOneMoveAtATime(t *testing.T) {
	w := newWorld(t)
	id := w.add(t)
	w.Wait = 500 * time.Millisecond
	started, done := make(chan struct{}), make(chan error)
	go func() {
		first := true
		done <- w.Move(context.Background(), id, "b", func(string) {
			if first {
				close(started)
				first = false
			}
		})
	}()
	<-started
	require.Equal(t, tenancy.StatusMigrating, w.routing(t, id).Status)
	require.ErrorIs(t, w.Move(t.Context(), id, "b", quiet), cells.ErrBusy)
	require.ErrorIs(t, w.Cancel(t.Context(), id), cells.ErrBusy)
	w.in(t, dsn.DefaultCell, id, `INSERT INTO pod.orders (note) VALUES ('before everybody knows')`)
	require.NoError(t, <-done)
	w.in(t, "b", id, `DO $$ BEGIN ASSERT (SELECT count(*) = 2 FROM pod.orders); END $$`)
}

func TestNewTenantsGoWhereFewestAre(t *testing.T) {
	w := newWorld(t)
	w.set(
		t,
		`INSERT INTO %s (id, name, state) VALUES ($1, 'from before cells', 'active')`,
		uuid.New(),
	)
	where := map[string]int{}
	for i := range 4 {
		id := uuid.New()
		w.set(
			t,
			`INSERT INTO %s (id, name, state) VALUES ($1, gen_random_uuid()::text, 'provisioning')`,
			id,
		)
		for range 2 { // The second one stays where the first one was.
			_, err := w.Provision(t.Context(), id)
			require.NoError(t, err, "%d", i)
		}
		var cell string
		require.NoError(t, w.Pool.QueryRow(t.Context(),
			`SELECT cell FROM `+entities.TableName+` WHERE id = $1`, id).Scan(&cell))
		w.in(t, cell, id, `SELECT * FROM pod.orders`)
		where[cell]++
	}
	require.Equal(t, map[string]int{"b": 3, "default": 1}, where)
	ids, err := w.Existing(t.Context())
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(ids), 4)
}

func TestACellThatFailsStopsTheNextOnes(t *testing.T) {
	w := newWorld(t)
	first, later := w.add(t), w.add(t)
	require.NoError(t, w.Move(t.Context(), first, "b", quiet))
	var seen []uuid.UUID
	note := func(_ string, id uuid.UUID, _ error) { seen = append(seen, id) }
	require.NoError(t, w.UpgradeAll(t.Context(), 1, note))
	require.Equal(t, []uuid.UUID{first, later}, seen)

	seen = nil
	w.All[0].Migrate = func(context.Context, string) error { return errors.New("bad migration") }
	require.ErrorContains(t, w.UpgradeAll(t.Context(), 1, note), "cell b")
	require.Equal(t, []uuid.UUID{first}, seen)
}

func TestFromEnv(t *testing.T) {
	first := testkit.NewEmptyDatabaseURL(t)
	t.Setenv("TENANT_CELLS", "b")
	t.Setenv("TENANT_DSN_TEMPLATE", template(t, first))
	t.Setenv("TENANT_ADMIN_DATABASE_URL", first)
	t.Setenv("TENANT_DSN_TEMPLATE_B", template(t, second(t)))
	open := func() (*cells.Cells, error) {
		store, err := dsn.FromEnv(nil)
		require.NoError(t, err)
		return cells.FromEnv(t.Context(), nil, store, some)
	}
	_, err := open()
	require.ErrorContains(t, err, "TENANT_ADMIN_DATABASE_URL_B")
	t.Setenv("TENANT_ADMIN_DATABASE_URL_B", "postgres://nobody@127.0.0.1:1/none")
	got, err := open()
	require.NoError(t, err, "a server that is down stops nobody")
	defer got.Close()
	require.Equal(t, "b", got.All[0].Name)
	require.False(t, got.All[0].New)
	require.True(t, got.All[1].New)
	_, err = got.Existing(t.Context())
	require.ErrorContains(t, err, "cell b")
	t.Setenv("TENANT_NEW_CELLS", "c")
	_, err = open()
	require.ErrorContains(t, err, `"c"`)
}

const owner, product = "tm_test_owner", "tm_test_product"

// as is address with another user.
func as(t *testing.T, address, role string) string {
	t.Helper()
	u, err := url.Parse(address)
	require.NoError(t, err)
	u.User = url.UserPassword(role, role)
	return u.String()
}

// roles makes the two roles of a product that is not the owner of its tables. Neither is a superuser.
func roles(t *testing.T, address string) {
	t.Helper()
	conn, err := connect(t.Context(), address)
	require.NoError(t, err)
	defer conn.Close(context.Background()) //nolint:errcheck
	_, err = conn.Exec(t.Context(), fmt.Sprintf(`
		DO $$ BEGIN
			CREATE ROLE %[1]s LOGIN CREATEDB PASSWORD '%[1]s';
			CREATE ROLE %[2]s LOGIN PASSWORD '%[2]s';
		EXCEPTION WHEN duplicate_object THEN NULL;
		END $$;
		GRANT %[2]s TO %[1]s`, owner, product))
	require.NoError(t, err)
}

func TestTheProductUsesRowsAndNothingElse(t *testing.T) {
	first, other := testkit.NewEmptyDatabaseURL(t), second(t)
	roles(t, first)
	roles(t, other)
	w := newWorldOf(t, as(t, first, owner), as(t, other, owner))
	for i := range w.All {
		w.All[i].AppRole = product
	}
	id := w.add(t)
	use := func(cell string) *pgx.Conn {
		address, err := w.store.For(dsn.Ref(cell, provision.DatabaseName(id)))
		require.NoError(t, err)
		conn, err := connect(t.Context(), as(t, address, product))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close(context.Background()) })
		return conn
	}
	refused := func(conn interface {
		Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	}, sql string) {
		t.Helper()
		_, err := conn.Exec(t.Context(), sql)
		var said *pgconn.PgError
		require.ErrorAs(t, err, &said, sql)
		require.Equal(t, "42501", said.Code, sql)
	}
	try := func(cell string) {
		conn := use(cell)
		for _, sql := range []string{
			`INSERT INTO pod.orders (note) VALUES ('new')`,
			`UPDATE pod.orders SET note = 'other' WHERE note = 'new'`,
			`DELETE FROM pod.orders WHERE note = 'other'`,
			`SELECT * FROM pod.history`,
		} {
			_, err := conn.Exec(t.Context(), sql)
			require.NoError(t, err, sql)
		}
		for _, sql := range []string{
			`DROP TABLE pod.orders CASCADE`,
			`ALTER TABLE pod.orders ADD COLUMN x int`,
			`TRUNCATE pod.orders CASCADE`,
			`CREATE TABLE pod.mine (id int)`,
			`CREATE DATABASE mine`,
			`SELECT rolpassword FROM pg_authid`,
		} {
			refused(conn, sql)
		}
	}
	try(dsn.DefaultCell)
	require.NoError(
		t,
		w.UpgradeAll(t.Context(), 1, func(string, uuid.UUID, error) {}),
		"again is no error",
	)
	require.NoError(t, w.Move(t.Context(), id, "b", quiet), "although the product is connected")
	try("b")
	require.NoError(t, w.Drop(t.Context(), id), "although the product is connected")

	require.NoError(t, registry.Grant(t.Context(), w.Pool, product))
	tx, err := w.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck
	_, err = tx.Exec(t.Context(), `SET LOCAL ROLE `+product)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `SELECT * FROM tm.tm_tenants`)
	require.NoError(t, err)
	for _, sql := range []string{
		`UPDATE tm.tm_tenants SET hostname = 'other.example.com'`,
		`INSERT INTO tm.tm_tenants (name) VALUES ('x')`,
		`DELETE FROM tm.tm_tenants`,
		`SELECT * FROM tm.tm_signups`,
		`SELECT * FROM meta_users`,
	} {
		inner, err := tx.Begin(t.Context())
		require.NoError(t, err)
		refused(inner, sql)
		require.NoError(t, inner.Rollback(t.Context()))
	}
	_, err = tx.Exec(
		t.Context(),
		`UPDATE tm.tm_tenants SET state = 'suspended', "deletionRequestedAt" = now(),
		"deletionEffectiveAt" = now(), updated_at = now(), version = version + 1`,
	)
	require.NoError(t, err)
}
