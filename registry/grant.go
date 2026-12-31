package registry

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/tenant-manager/entities"
)

// Grant lets the role of a product use this Registry and lifecycle.Service on tenant-manager's database:
// it can read the tenants, schedule a deletion or cancel it, and report the members of a workspace. Nothing else there
// is open to it, such as accounts and sign-ups. pool belongs to the owner of the tables.
func Grant(ctx context.Context, pool *pgxpool.Pool, role string) error {
	to := pgx.Identifier{role}.Sanitize()
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		GRANT USAGE ON SCHEMA tm TO %s;
		GRANT SELECT, INSERT, UPDATE, DELETE ON "tm"."tm_memberships", "tm"."tm_membership_reports" TO %s;
		GRANT SELECT, UPDATE (%q, %q, %q, updated_at, version) ON %s TO %s`,
		to, to,
		entities.FieldState,
		entities.FieldDeletionRequestedAt,
		entities.FieldDeletionEffectiveAt,
		entities.TableName, to,
	)); err != nil {
		return fmt.Errorf("letting %s read the tenants: %w", role, err)
	}
	return nil
}
