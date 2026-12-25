package registry

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/metap-org/metap/pkg/tenancy"

	"github.com/metap-org/tenant-manager/entities"
)

// WakeChannel is where a product says which tenant has to wake up. `tenant-manager sleeper` listens there.
const WakeChannel = "tenant_manager_wake"

var _ tenancy.TenantWaker = (*Registry)(nil)

// Wake asks `tenant-manager sleeper` to bring the database of a tenant back, and waits until it is there. A login that
// may only read the tenants can do this.
func (r *Registry) Wake(ctx context.Context, id uuid.UUID) error {
	look := fmt.Sprintf(
		`SELECT coalesce(%q, '') FROM %s WHERE id = $1`,
		entities.FieldSleep,
		entities.TableName,
	)
	var asked time.Time
	for {
		var sleep string
		if err := r.pool.QueryRow(ctx, look, id).Scan(&sleep); err != nil {
			return fmt.Errorf("looking whether the tenant is awake: %w", err)
		}
		if sleep == "" {
			return nil
		}
		// Nobody may have listened the last time.
		if time.Since(asked) > 2*time.Second {
			if _, err := r.pool.Exec(
				ctx,
				`SELECT pg_notify($1, $2)`,
				WakeChannel,
				id.String(),
			); err != nil {
				return fmt.Errorf("asking for the tenant: %w", err)
			}
			asked = time.Now()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the tenant is still %s: %w", sleep, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
