// Package registry is the tenant registry a product plugs into metap's tenancy.Router
// (tenancy.NewRouterForRegistry(pool, registry, store)): it answers, for a tenant
// id, whether the tenant may be served and which database holds its data.
package registry

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/metap/pkg/tenancy"

	"github.com/metap-org/tenant-manager/dsn"
	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/provision"
)

// Registry reads tenants from tenant-manager's own database.
type Registry struct {
	pool *pgxpool.Pool
	// cell is the only one that this process serves, "" for all.
	cell string
}

var (
	_ tenancy.TenantRegistry = (*Registry)(nil)
	_ tenancy.TenantLister   = (*Registry)(nil)
)

// New builds a Registry over tenant-manager's database.
func New(pool *pgxpool.Pool) *Registry { return &Registry{pool: pool} }

// InCell is the same Registry for a process that serves the tenants of one cell: List leaves out the others, and
// Get refuses them with ErrElsewhere. A metap with tenancy.PartialRegistry answers 421 then, and package cellproxy
// sends the request to the right cell.
func (r *Registry) InCell(cell string) *Registry {
	return &Registry{
		pool: r.pool,
		cell: cell,
	}
}

// Partial is whether the Registry leaves out tenants, see InCell.
func (r *Registry) Partial() bool { return r.cell != "" }

// ErrElsewhere is a tenant of another cell. metap knows it by its method.
var ErrElsewhere error = elsewhere{}

type elsewhere struct{}

func (elsewhere) Error() string         { return "this tenant is in another cell" }
func (elsewhere) TenantElsewhere() bool { return true }

// Cell is where the tenant is, "" for one that this registry has never heard of.
func (r *Registry) Cell(ctx context.Context, id uuid.UUID) (string, error) {
	var cell string
	err := r.pool.QueryRow(
		ctx,
		fmt.Sprintf(
			`SELECT coalesce(%q, $2) FROM %s WHERE id = $1`,
			entities.FieldCell,
			entities.TableName,
		),
		id,
		dsn.DefaultCell,
	).Scan(&cell)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return cell, err
}

// Get routes a tenant id. A tenant this registry has never heard of is refused (deleted), never
// served from somewhere else: the Router would otherwise treat "no row" as the shared database.
func (r *Registry) Get(ctx context.Context, id uuid.UUID) (*tenancy.TenantRouting, error) {
	var state, cell, movingTo, sleep string
	err := r.pool.QueryRow(
		ctx,
		fmt.Sprintf(
			`SELECT %q, coalesce(%q, ''), coalesce(%q, ''), coalesce(%q, '') FROM %s WHERE id = $1 AND deleted = false`,
			entities.FieldState,
			entities.FieldCell,
			entities.FieldMovingTo,
			entities.FieldSleep,
			entities.TableName,
		),
		id,
	).Scan(&state, &cell, &movingTo, &sleep)
	unknown := errors.Is(err, pgx.ErrNoRows)
	if unknown {
		state, err = entities.StateDeleted, nil
	}
	if err != nil {
		return nil, err
	}
	if !unknown && r.cell != "" && r.cell != cmp.Or(cell, dsn.DefaultCell) {
		return nil, ErrElsewhere
	}
	status, err := status(state, movingTo, sleep)
	if err != nil {
		return nil, err
	}
	return &tenancy.TenantRouting{
		Status:   status,
		Strategy: strategy(cell, id),
	}, nil
}

func strategy(cell string, id uuid.UUID) tenancy.TenantStrategy {
	return tenancy.DedicatedDbStrategy(dsn.Ref(cell, provision.DatabaseName(id)))
}

// List implements tenancy.TenantLister: the tenants whose own database exists and may hold work —
// active and suspended ones. A tenant still provisioning has no database to visit yet and a deleted
// one is gone, so a caller draining audit entries or bootstrapping accounts never opens either. Nor one that sleeps, as
// work in the background would wake it.
func (r *Registry) List(ctx context.Context) ([]tenancy.TenantSummary, error) {
	rows, err := r.pool.Query(
		ctx,
		fmt.Sprintf(
			`SELECT id, %q, created_at, coalesce(%q, ''), coalesce(%q, '') FROM %s
			 WHERE deleted = false AND %q IN ($1, $2) AND ($3 = '' OR coalesce(%q, $4) = $3) AND coalesce(%q, '') = ''
			 ORDER BY created_at, id`,
			entities.FieldState,
			entities.FieldCell,
			entities.FieldMovingTo,
			entities.TableName,
			entities.FieldState,
			entities.FieldCell,
			entities.FieldSleep,
		),
		entities.StateActive,
		entities.StateSuspended,
		r.cell,
		dsn.DefaultCell,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []tenancy.TenantSummary
	for rows.Next() {
		var (
			id      uuid.UUID
			state   string
			created time.Time
			cell    string
			moving  string
		)
		if err := rows.Scan(&id, &state, &created, &cell, &moving); err != nil {
			return nil, err
		}
		st, err := status(state, moving, "")
		if err != nil {
			return nil, err
		}
		out = append(out, tenancy.TenantSummary{
			ID:        id,
			Status:    st,
			CreatedAt: created,
			Strategy:  strategy(cell, id),
		})
	}
	return out, rows.Err()
}

// status of a tenant. While its database moves only an active one would be served, so only that one differs.
func status(state, movingTo, sleep string) (tenancy.TenantStatus, error) {
	if state == entities.StateActive {
		switch {
		case movingTo != "":
			return tenancy.StatusMigrating, nil
		case sleep != "":
			// Also one that closes: waking it opens it at once.
			return tenancy.StatusAsleep, nil
		}
	}
	switch state {
	case entities.StateProvisioning:
		return tenancy.StatusProvisioning, nil
	case entities.StateActive:
		return tenancy.StatusActive, nil
	case entities.StateSuspended:
		return tenancy.StatusSuspended, nil
	case entities.StateDeleted:
		return tenancy.StatusDeleted, nil
	}
	return 0, fmt.Errorf("tenant has an unknown state %q", state)
}
