// Package cells spreads tenant databases over several Postgres servers. A cell is one of them. The operator
// names them in the environment, and a tenant's row says in which one its database is.
package cells

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/tenant-manager/dsn"
	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/provision"
)

// Cell is one server.
type Cell struct {
	Name string
	// New says that new tenants may get their database here.
	New bool
	provision.Provisioner
}

// Cells provisions, migrates and drops the database of a tenant in the cell where it is, and moves it to
// another one.
type Cells struct {
	// Pool is tenant-manager's own database.
	Pool *pgxpool.Pool
	// All is in the order in which they are migrated. One of them is dsn.DefaultCell.
	All []Cell
	// Wait is how long Move lets the services of the product find out that a tenant is not served. They
	// remember an answer of the registry for 30 seconds.
	Wait time.Duration
	// JobsDatabase is the database of the product in each cell, when each cell has its own with a job queue of
	// metap. Move then takes the jobs of the tenant along. "" when the cells share one queue.
	JobsDatabase string
}

// FromEnv connects to the server of each cell of TENANT_CELLS. TENANT_NEW_CELLS names those that get new
// tenants: the default one if it is empty.
func FromEnv(
	ctx context.Context,
	pool *pgxpool.Pool,
	store *dsn.Store,
	migrate provision.Migrate,
) (*Cells, error) {
	names := dsn.CellsFromEnv()
	var open []string
	for name := range strings.SplitSeq(os.Getenv("TENANT_NEW_CELLS"), ",") {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if !slices.Contains(names, name) {
			return nil, fmt.Errorf("TENANT_NEW_CELLS: %q is not in TENANT_CELLS", name)
		}
		open = append(open, name)
	}
	if len(open) == 0 {
		open = []string{dsn.DefaultCell}
	}
	out := &Cells{
		Pool: pool,
		Wait: 35 * time.Second,

		JobsDatabase: os.Getenv("TENANT_JOBS_DATABASE"),
	}
	for _, name := range names {
		url, err := dsn.EnvOf("TENANT_ADMIN_DATABASE_URL", name)
		if err != nil {
			out.Close()
			return nil, err
		}
		// It does not connect yet, so a server that is down stops only its own tenants.
		admin, err := pgxpool.New(ctx, url)
		if err != nil {
			out.Close()
			return nil, fmt.Errorf("the admin connection of cell %s: %w", name, err)
		}
		cell := New(name, slices.Contains(open, name), admin, store, migrate)
		cell.AppRole = os.Getenv("TENANT_APP_ROLE")
		out.All = append(out.All, cell)
	}
	return out, nil
}

// New is a Cell whose databases have the connection strings of store.
func New(
	name string,
	forNew bool,
	admin *pgxpool.Pool,
	store *dsn.Store,
	migrate provision.Migrate,
) Cell {
	return Cell{
		Name: name,
		New:  forNew,
		Provisioner: provision.Provisioner{
			Admin: admin,
			DSN: func(database string) (string, error) {
				return store.For(dsn.Ref(name, database))
			},
			Migrate: migrate,
		},
	}
}

// Close closes the admin connections.
func (c *Cells) Close() {
	for _, cell := range c.All {
		cell.Admin.Close()
	}
}

func (c *Cells) named(name string) (*Cell, error) {
	if name == "" {
		name = dsn.DefaultCell
	}
	for i := range c.All {
		if c.All[i].Name == name {
			return &c.All[i], nil
		}
	}
	return nil, fmt.Errorf("there is no cell %q in TENANT_CELLS", name)
}

// Provision creates the database of a tenant that has none yet, in the cell with the fewest tenants of those
// that take new ones. It can run again after a failure, and stays in the cell of the first time.
func (c *Cells) Provision(ctx context.Context, id uuid.UUID) (string, error) {
	name, err := c.place(ctx, id)
	if err != nil {
		return "", err
	}
	cell, err := c.named(name)
	if err != nil {
		return "", err
	}
	return cell.Provision(ctx, id)
}

func (c *Cells) place(ctx context.Context, id uuid.UUID) (string, error) {
	var names []string
	for _, cell := range c.All {
		if cell.New {
			names = append(names, cell.Name)
		}
	}
	// Two at the same time may choose the same cell. It does not have to be exact.
	if _, err := c.Pool.Exec(ctx, fmt.Sprintf(
		`UPDATE %[1]s SET %[2]q = (
			SELECT cell_name FROM unnest($2::text[]) WITH ORDINALITY AS open_cells (cell_name, place)
			ORDER BY (
				SELECT count(*) FROM %[1]s WHERE NOT deleted AND coalesce(%[2]q, $3) = cell_name
			), place LIMIT 1)
		 WHERE id = $1 AND %[2]q IS NULL AND %[3]q = $4`,
		entities.TableName, entities.FieldCell, entities.FieldState),
		id, names, dsn.DefaultCell, entities.StateProvisioning); err != nil {
		return "", fmt.Errorf("choosing a cell: %w", err)
	}
	row, err := c.row(ctx, id)
	return row.cell, err
}

// row is where a tenant is.
type row struct {
	state, cell, movingTo, sleep string
}

func (c *Cells) row(ctx context.Context, id uuid.UUID) (row, error) {
	out := row{}
	err := c.Pool.QueryRow(ctx, fmt.Sprintf(
		`SELECT %q, coalesce(%q, $2), coalesce(%q, ''), coalesce(%q, '') FROM %s WHERE id = $1`,
		entities.FieldState,
		entities.FieldCell,
		entities.FieldMovingTo,
		entities.FieldSleep,
		entities.TableName,
	),
		id, dsn.DefaultCell).Scan(&out.state, &out.cell, &out.movingTo, &out.sleep)
	if err != nil {
		return out, fmt.Errorf("reading the tenant: %w", err)
	}
	return out, nil
}

// UpgradeAll migrates the database that each active and suspended tenant has, one cell after the other in the
// order of TENANT_CELLS. A failure stops it before the next cell, so the first one can be a cell for tests.
// done hears about each tenant. One that sleeps is migrated when it wakes up.
func (c *Cells) UpgradeAll(
	ctx context.Context, parallel int, done func(cell string, id uuid.UUID, err error),
) error {
	rows, err := c.Pool.Query(ctx, fmt.Sprintf(
		`SELECT id, coalesce(%q, $1), coalesce(%q, '') FROM %s
		 WHERE NOT deleted AND %q IN ($2, $3) AND coalesce(%q, '') = '' ORDER BY created_at, id`,
		entities.FieldCell,
		entities.FieldMovingTo,
		entities.TableName,
		entities.FieldState,
		entities.FieldSleep,
	),
		dsn.DefaultCell, entities.StateActive, entities.StateSuspended)
	if err != nil {
		return fmt.Errorf("listing the tenants: %w", err)
	}
	defer rows.Close()
	tenants := map[string][]uuid.UUID{}
	for rows.Next() {
		var (
			id             uuid.UUID
			cell, movingTo string
		)
		if err := rows.Scan(&id, &cell, &movingTo); err != nil {
			return fmt.Errorf("listing the tenants: %w", err)
		}
		if movingTo != "" {
			err := fmt.Errorf(
				"tenant %s moves to cell %s: finish or cancel that first",
				id,
				movingTo,
			)
			done(cell, id, err)
			return err
		}
		if _, err := c.named(cell); err != nil {
			return err
		}
		tenants[cell] = append(tenants[cell], id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("listing the tenants: %w", err)
	}
	for i := range c.All {
		cell := &c.All[i]
		if err := cell.UpgradeAll(
			ctx,
			tenants[cell.Name],
			parallel,
			func(id uuid.UUID, err error) { done(cell.Name, id, err) },
		); err != nil {
			return fmt.Errorf("cell %s: %w", cell.Name, err)
		}
	}
	return nil
}

// Existing lists the tenants that have a database in any cell. A cell that is down is an error, after the
// others were asked.
func (c *Cells) Existing(ctx context.Context) ([]uuid.UUID, error) {
	var (
		all    []uuid.UUID
		failed []error
	)
	for i := range c.All {
		ids, err := c.All[i].Existing(ctx)
		if err != nil {
			failed = append(failed, fmt.Errorf("cell %s: %w", c.All[i].Name, err))
		}
		for _, id := range ids {
			if !slices.Contains(all, id) {
				all = append(all, id)
			}
		}
	}
	return all, errors.Join(failed...)
}

// Drop removes the database of the tenant in each cell, and what Move left of it.
func (c *Cells) Drop(ctx context.Context, id uuid.UUID) error {
	var failed []error
	for i := range c.All {
		cell := &c.All[i]
		err := cell.Drop(ctx, id)
		if err == nil {
			err = cell.dropRetired(ctx, id)
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("cell %s: %w", cell.Name, err))
		}
	}
	return errors.Join(failed...)
}
