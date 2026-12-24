// Package registry is the tenant registry a product plugs into metap's tenancy.Router
// (tenancy.NewRouterForRegistry(pool, registry, store)): it answers, for a tenant
// id, whether the tenant may be served and which database holds its data.
package registry

import (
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
type Registry struct{ pool *pgxpool.Pool }

var (
	_ tenancy.TenantRegistry = (*Registry)(nil)
	_ tenancy.TenantLister   = (*Registry)(nil)
)

// New builds a Registry over tenant-manager's database.
func New(pool *pgxpool.Pool) *Registry { return &Registry{pool: pool} }

// Get routes a tenant id. A tenant this registry has never heard of is refused (deleted), never
// served from somewhere else: the Router would otherwise treat "no row" as the shared database.
func (r *Registry) Get(ctx context.Context, id uuid.UUID) (*tenancy.TenantRouting, error) {
	var state, cell, movingTo string
	err := r.pool.QueryRow(
		ctx,
		fmt.Sprintf(
			`SELECT %q, coalesce(%q, ''), coalesce(%q, '') FROM %s WHERE id = $1 AND deleted = false`,
			entities.FieldState,
			entities.FieldCell,
			entities.FieldMovingTo,
			entities.TableName,
		),
		id,
	).Scan(&state, &cell, &movingTo)
	if errors.Is(err, pgx.ErrNoRows) {
		state, err = entities.StateDeleted, nil
	}
	if err != nil {
		return nil, err
	}
	status, err := status(state, movingTo)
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
// one is gone, so a caller draining audit entries or bootstrapping accounts never opens either.
func (r *Registry) List(ctx context.Context) ([]tenancy.TenantSummary, error) {
	rows, err := r.pool.Query(
		ctx,
		fmt.Sprintf(
			`SELECT id, %q, created_at, coalesce(%q, ''), coalesce(%q, '') FROM %s
			 WHERE deleted = false AND %q IN ($1, $2) ORDER BY created_at, id`,
			entities.FieldState,
			entities.FieldCell,
			entities.FieldMovingTo,
			entities.TableName,
			entities.FieldState,
		),
		entities.StateActive,
		entities.StateSuspended,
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
		st, err := status(state, moving)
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
func status(state, movingTo string) (tenancy.TenantStatus, error) {
	if state == entities.StateActive && movingTo != "" {
		return tenancy.StatusMigrating, nil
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
