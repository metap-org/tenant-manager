// Package provision creates and drops a tenant's database.
package provision

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/metap-org/metap/migrations"
	"github.com/metap-org/metap/pkg/db"
	dbmigrate "github.com/metap-org/metap/pkg/db/migrate"
)

// Codes of Postgres.
const (
	insufficientPrivilege = "42501"
	objectInUse           = "55006"
)

// DatabaseName is the database of a tenant, derived from its id and nothing else.
func DatabaseName(id uuid.UUID) string {
	return fmt.Sprintf("tenant_%x", [16]byte(id))
}

// Migrate brings a freshly created database to the schema a product needs; dsn is the new
// database's connection string. It must be safe to run again on a database it already migrated.
type Migrate func(ctx context.Context, dsn string) error

// DSN resolves a tenant database name to its connection string (dsn.Store.For).
type DSN func(database string) (string, error)

// Provisioner creates tenant databases. Admin is a pool on a database of the same server whose
// role may CREATE and DROP DATABASE; it never touches tenant data.
type Provisioner struct {
	Admin   *pgxpool.Pool
	DSN     DSN
	Migrate Migrate
	// AppRole is the role with which the product uses the databases, when that is not the one of DSN. It gets
	// the rights of Grant after each migration.
	AppRole string
}

// bring migrates the database of dsn, and lets the product use it.
func (p *Provisioner) bring(ctx context.Context, name, dsn string) error {
	if err := p.Migrate(ctx, dsn); err != nil {
		return fmt.Errorf("migrating database %s: %w", name, err)
	}
	return p.Open(ctx, name, dsn)
}

// Open lets the product use a database that has its tables already, such as a copy.
func (p *Provisioner) Open(ctx context.Context, name, dsn string) error {
	if p.AppRole == "" {
		return nil
	}
	if err := Grant(ctx, dsn, p.AppRole); err != nil {
		return fmt.Errorf("letting %s use database %s: %w", p.AppRole, name, err)
	}
	return nil
}

// Provision creates the tenant's database when it does not exist, then migrates it. Running it
// again for the same tenant migrates again and creates nothing, so a half-finished provision can
// be repeated. A database is never dropped here.
func (p *Provisioner) Provision(ctx context.Context, id uuid.UUID) (string, error) {
	name := DatabaseName(id)
	var exists bool
	if err := p.Admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, name).
		Scan(&exists); err != nil {
		return "", fmt.Errorf("checking for database %s: %w", name, err)
	}
	if !exists {
		// The name is derived from a uuid, so it is safe; it is quoted anyway because CREATE
		// DATABASE takes no bind parameters.
		if _, err := p.Admin.Exec(
			ctx,
			"CREATE DATABASE "+pgx.Identifier{name}.Sanitize(),
		); err != nil {
			return "", fmt.Errorf("creating database %s: %w", name, err)
		}
	}
	dsn, err := p.DSN(name)
	if err != nil {
		return "", err
	}
	if err := p.bring(ctx, name, dsn); err != nil {
		return "", err
	}
	return name, nil
}

// Upgrade migrates the database that a tenant already has. Unlike Provision it creates nothing, so a
// tenant whose database is missing is an error and does not come back empty.
func (p *Provisioner) Upgrade(ctx context.Context, id uuid.UUID) error {
	name := DatabaseName(id)
	dsn, err := p.DSN(name)
	if err != nil {
		return err
	}
	return p.bring(ctx, name, dsn)
}

// UpgradeAll runs Upgrade for each tenant, at most parallel at a time, and tells done about each. One
// that fails does not stop the others. The error joins all failures.
func (p *Provisioner) UpgradeAll(
	ctx context.Context, ids []uuid.UUID, parallel int, done func(id uuid.UUID, err error),
) error {
	var (
		group errgroup.Group
		mu    sync.Mutex
		all   []error
	)
	group.SetLimit(max(parallel, 1))
	for _, id := range ids {
		group.Go(func() error {
			err := ctx.Err()
			if err == nil {
				err = p.Upgrade(ctx, id)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				all = append(all, err)
			}
			done(id, err)
			return nil
		})
	}
	_ = group.Wait()
	return errors.Join(all...)
}

// Drop removes the tenant's database and everything in it. It is the one destructive call here and
// is never made on a tenant's behalf automatically.
func (p *Provisioner) Drop(ctx context.Context, id uuid.UUID) error {
	return DropDatabase(ctx, p.Admin, DatabaseName(id))
}

// DropDatabase removes a database and closes the connections to it. When autovacuum works in it, Postgres lets only a
// superuser do both at once. Without FORCE it stops autovacuum for anybody, but no other connection.
func DropDatabase(ctx context.Context, admin *pgxpool.Pool, name string) error {
	drop := "DROP DATABASE IF EXISTS " + pgx.Identifier{name}.Sanitize()
	var err error
	for range 3 {
		var said *pgconn.PgError
		_, err = admin.Exec(ctx, drop+" WITH (FORCE)")
		if errors.As(err, &said) && said.Code == insufficientPrivilege {
			_, err = admin.Exec(ctx, drop)
		}
		if !errors.As(err, &said) || said.Code != objectInUse {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("dropping database %s: %w", name, err)
	}
	return nil
}

// Existing lists the tenants that have a database on the server, read from the database names alone
// (DatabaseName reversed). A name that does not parse as a tenant database is left out.
func (p *Provisioner) Existing(ctx context.Context) ([]uuid.UUID, error) {
	rows, err := p.Admin.Query(
		ctx,
		`SELECT datname FROM pg_database WHERE datname LIKE 'tenant\_%'`,
	)
	if err != nil {
		return nil, fmt.Errorf("listing tenant databases: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("listing tenant databases: %w", err)
	}
	var ids []uuid.UUID
	for _, n := range names {
		id, err := uuid.Parse(strings.TrimPrefix(n, "tenant_"))
		if err != nil || DatabaseName(id) != n {
			continue
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// ProductMigrations is the Migrate of a product: metap's platform migrations, then the product's own
// (product.FS, written by the product's `migrate generate`). Without a product (zero Product.FS) only
// the platform's run.
func ProductMigrations(product dbmigrate.Product) Migrate {
	return func(ctx context.Context, dsn string) error {
		pool, err := db.ConnectForMigrate(ctx, dsn)
		if err != nil {
			return err
		}
		defer pool.Close()
		if _, err := dbmigrate.RunFS(ctx, pool, migrations.FS); err != nil {
			return fmt.Errorf("platform migrations: %w", err)
		}
		if product.FS == nil {
			return nil
		}
		if _, err := product.Up(ctx, pool); err != nil {
			return fmt.Errorf("product migrations: %w", err)
		}
		return nil
	}
}
