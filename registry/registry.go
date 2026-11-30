// Package registry is the tenant registry a product plugs into metap's tenancy.Router
// (tenancy.NewRouter(pool, tenancy.NewRegistryCache(registry), store)): it answers, for a tenant
// id, whether the tenant may be served and which database holds its data.
package registry

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/metap/pkg/tenancy"

	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/provision"
)

// Registry reads tenants from tenant-manager's own database.
type Registry struct{ pool *pgxpool.Pool }

var _ tenancy.TenantRegistry = (*Registry)(nil)

// New builds a Registry over tenant-manager's database.
func New(pool *pgxpool.Pool) *Registry { return &Registry{pool: pool} }

// Get routes a tenant id. A tenant this registry has never heard of is refused (deleted), never
// served from somewhere else: the Router would otherwise treat "no row" as the shared database.
func (r *Registry) Get(ctx context.Context, id uuid.UUID) (*tenancy.TenantRouting, error) {
	var state string
	err := r.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT %q FROM %s WHERE id = $1 AND deleted = false`, entities.FieldState, entities.TableName), id).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return &tenancy.TenantRouting{Status: tenancy.StatusDeleted, Strategy: tenancy.DedicatedDbStrategy(provision.DatabaseName(id))}, nil
	}
	if err != nil {
		return nil, err
	}
	status, err := status(state)
	if err != nil {
		return nil, err
	}
	return &tenancy.TenantRouting{Status: status, Strategy: tenancy.DedicatedDbStrategy(provision.DatabaseName(id))}, nil
}

func status(state string) (tenancy.TenantStatus, error) {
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
